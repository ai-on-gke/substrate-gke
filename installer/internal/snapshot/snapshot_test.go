// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package snapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-on-gke/substrate-gke/installer/internal/execx"
	"github.com/ai-on-gke/substrate-gke/installer/internal/state"
)

func fakeCheckout(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "substrate")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	gomod := "module github.com/agent-substrate/substrate\n\ngo " + MinGoVersion + "\n"
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRootDefaultsToAPinnedCacheDir(t *testing.T) {
	got, managed, err := Root("")
	if err != nil {
		t.Fatal(err)
	}
	if !managed {
		t.Error("the default root must be installer-managed")
	}
	// Keyed by commit so bumping the pin cannot reuse a stale tree.
	if want := "substrate-" + ShortCommit(); filepath.Base(got) != want {
		t.Errorf("Root() = %q, want a directory named %q", got, want)
	}
	// The tree is fetched on demand, so Root must not require it to exist.
	if _, err := os.Stat(got); err == nil {
		t.Skip("cache dir already populated on this machine")
	}
}

func TestRootAcceptsAnExplicitCheckout(t *testing.T) {
	root := fakeCheckout(t)
	got, managed, err := Root(root)
	if err != nil {
		t.Fatal(err)
	}
	if managed {
		t.Error("a user-supplied checkout must not be installer-managed")
	}
	if got != root {
		t.Errorf("Root(explicit) = %q, want %q", got, root)
	}
}

func TestRootRejectsANonCheckout(t *testing.T) {
	if _, _, err := Root(t.TempDir()); err == nil {
		t.Fatal("want an error for a directory without go.mod")
	}
}

func TestPinIsAFullCommitSHA(t *testing.T) {
	if len(Commit) != 40 {
		t.Fatalf("Commit must be a full 40-char SHA, got %d chars: %q", len(Commit), Commit)
	}
	for _, r := range Commit {
		if !strings.ContainsRune("0123456789abcdef", r) {
			t.Fatalf("Commit is not lowercase hex: %q", Commit)
		}
	}
}

// The fetch must name an exact commit: a branch or tag would silently drift.
func TestEnsureFetchesThePinnedCommitShallowly(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	script := b.Bootstrap(testSetup(t)).Argv[2]

	for _, want := range []string{
		"fetch -q --depth 1 " + ShellQuote(RepoURL) + " " + Commit,
		"checkout -q FETCH_HEAD",
		`cd "${SUBSTRATE_DIR}"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("fetch preamble missing %q:\n%s", want, script)
		}
	}
	// Idempotent: a complete tree is reused rather than re-fetched.
	if !strings.Contains(script, `if [ ! -e "${SUBSTRATE_DIR}/`+CompleteMarker+`" ]; then`) {
		t.Errorf("fetch preamble is not guarded by the completion marker:\n%s", script)
	}
}

// An interrupted fetch must not leave anything the next run would trust, so
// the tree is built in a staging directory and moved into place at the end.
func TestEnsureStagesTheTreeAndPublishesItAtomically(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	script := b.Bootstrap(testSetup(t)).Argv[2]

	if strings.Contains(script, `git -C "${SUBSTRATE_DIR}"`) {
		t.Errorf("git must work in the staging dir, never in the published one:\n%s", script)
	}
	marker := strings.Index(script, `touch "${STAGE}/`+CompleteMarker)
	publish := strings.Index(script, `mv "${STAGE}" "${SUBSTRATE_DIR}"`)
	switch {
	case marker < 0:
		t.Errorf("fetch never writes the completion marker:\n%s", script)
	case publish < 0:
		t.Errorf("fetch never moves the staged tree into place:\n%s", script)
	case marker > publish:
		t.Errorf("the marker must land before the tree is published:\n%s", script)
	}
	// Reclaiming disk is Cleanup's job, after the install has succeeded. A
	// fetch that deleted things could not be safely retried.
	if strings.Contains(script, "rm -rf \"${STAGE}/.git\"") {
		t.Errorf("the fetch must not reclaim disk; that is deferred to Cleanup:\n%s", script)
	}
}

// Cleanup runs only after a successful install, so it may delete — but only
// things this installer created.
func TestCleanupReclaimsOnlyWhatTheInstallerCreated(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, treePrefix+"abc123456789")
	mkdir := func(parts ...string) string {
		p := filepath.Join(parts...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mkdir(root, ".git")
	mkdir(root, "cmd", "ate-setup")
	stale := mkdir(base, treePrefix+"0ldc0mm1t")
	partial := mkdir(base, treePrefix+"abc123456789.partial.aB3xQ1")
	unrelated := mkdir(base, "some-other-tool")

	if err := NewBuilder(root, true).Cleanup(); err != nil {
		t.Fatal(err)
	}

	// The managed tree is scratch space for one install, so it goes too —
	// nothing here is meant to be worked in or kept.
	for _, gone := range []string{root, stale, partial} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed", gone)
		}
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("cleanup must not touch directories it did not create: %v", err)
	}
}

// Nothing fetched, nothing to clean — and no error for it.
func TestCleanupToleratesAnAbsentCache(t *testing.T) {
	root := filepath.Join(t.TempDir(), "never-created", treePrefix+"abc123456789")
	if err := NewBuilder(root, true).Cleanup(); err != nil {
		t.Errorf("cleanup of an absent cache should be a no-op, got %v", err)
	}
}

// Deleting a tree the user pointed us at would be destroying their work, not
// tidying ours — and now that cleanup removes whole trees, the stakes are the
// user's entire checkout.
func TestCleanupNeverTouchesAnExplicitCheckout(t *testing.T) {
	root := fakeCheckout(t)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := NewBuilder(root, false).Cleanup(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{root, filepath.Join(root, ".git"), filepath.Join(root, "go.mod")} {
		if _, err := os.Stat(want); err != nil {
			t.Errorf("cleanup destroyed part of a user-supplied checkout (%s): %v", want, err)
		}
	}
}

// The teardown command has to work on a machine where the managed tree is
// already gone and in a shell opened weeks later, so it must not reference
// the cache, must carry the install's own target in its environment rather
// than trusting whatever kubectl context is ambient, and must reclaim its
// temporary checkout — a paste must not strand a full tree in $TMPDIR.
func TestTeardownCommandStandsAlone(t *testing.T) {
	cmd := NewBuilder("/tmp/substrate-pin", true).TeardownCommand(testSetup(t), "")
	for _, want := range []string{
		RepoURL, Commit, "mktemp -d",
		`trap 'rm -rf "$d"' EXIT`,
		"PROJECT_ID=" + ShellQuote("acme"),
		"CLUSTER_NAME=" + ShellQuote("substrate-test"),
		"CLUSTER_LOCATION=" + ShellQuote("us-west1-c"),
		"NO_DEV_ENV=1 go run ./cmd/ate-setup delete ate-system",
		// ate-setup fetches its credentials into the installer's kubeconfig,
		// as the install did, never into the pasting shell's.
		"KUBECONFIG=" + ShellQuote(KubeconfigPath("acme", "substrate-test", "us-west1-c")),
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("teardown command missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, treePrefix+ShortCommit()) {
		t.Errorf("teardown command points at the removed cache:\n%s", cmd)
	}
	// It is offered as a copy-paste, so it has to parse as one.
	if err := exec.Command("bash", "-n", "-c", cmd).Run(); err != nil {
		t.Errorf("teardown command is not valid shell: %v\n%s", err, cmd)
	}
}

// The wizard's in-place teardown carries the cluster in its own env, so it
// can only ever delete from the cluster it names, never whatever context is
// ambient — and a cluster name with a space must not split it.
// The installer's teardowns take back the kubeconfig the install left: the
// guard's [t] removes it after the namespace is gone, never before (the wait
// reads it), and the pasted delete removes it only when ate-setup succeeded.
// A failed teardown keeps it, so a retry has the cluster's credentials.
func TestTeardownRemovesTheInstallersKubeconfig(t *testing.T) {
	st := testSetup(t)
	b := NewBuilder("/tmp/substrate-pin", true)
	path := ShellQuote(KubeconfigPath(st.ProjectID, st.ClusterName, st.Zone))

	del := b.DeleteAteSystem(st.ProjectID, st.ClusterName, st.Zone, false)
	script := del.Argv[len(del.Argv)-1]
	wait, rm := strings.Index(script, "kubectl wait --for=delete namespace/ate-system"), strings.LastIndex(script, `rm -f "$KUBECONFIG"`)
	if wait < 0 || rm < wait {
		t.Errorf("[t] teardown does not remove the kubeconfig after the namespace wait:\n%s", script)
	}
	if !strings.Contains(script, "export KUBECONFIG="+path) {
		t.Errorf("[t] teardown removes $KUBECONFIG without exporting it first:\n%s", script)
	}
	for name, cmd := range map[string]string{
		"teardown":          b.TeardownCommand(st, ""),
		"explicit teardown": b.TeardownCommand(st, "/tmp/substrate"),
	} {
		if !strings.Contains(cmd, "delete ate-system && rm -f "+path) {
			t.Errorf("%s does not remove the kubeconfig after a successful delete:\n%s", name, cmd)
		}
	}
}

// ate-setup checks the settings of every command, and refuses a gateway skip
// beside an allowlist. A delete reads neither, so it must not inherit a skip
// that the caller exports.
func TestDeleteDoesNotInheritAGatewaySkip(t *testing.T) {
	st := testSetup(t)
	b := NewBuilder(fakeCheckout(t), false)
	del := b.DeleteAteSystem(st.ProjectID, st.ClusterName, st.Zone, false)
	for name, cmd := range map[string]string{
		"teardown":          b.TeardownCommand(st, ""),
		"explicit teardown": b.TeardownCommand(st, "/tmp/substrate"),
		"delete":            del.Argv[len(del.Argv)-1],
	} {
		if want := NoAtenetRouterEnv + "=false " + NoAtenetEgressEnv + "=false KUBECTL_CONTEXT="; !strings.Contains(cmd, want) {
			t.Errorf("%s command lacks %q:\n%s", name, want, cmd)
		}
	}
}

func TestDeleteAteSystemNamesTheCluster(t *testing.T) {
	spec := NewBuilder("/tmp/substrate-pin", true).DeleteAteSystem("acme", "prod cluster", "us-west1-c", false)
	script := spec.Argv[len(spec.Argv)-1]
	for _, want := range []string{
		"PROJECT_ID=" + ShellQuote("acme"),
		"CLUSTER_NAME=" + ShellQuote("prod cluster"),
		"CLUSTER_LOCATION=" + ShellQuote("us-west1-c"),
		"NO_DEV_ENV=1 go run ./cmd/ate-setup delete ate-system",
		// ate-setup returns while the namespace is still deleting; the
		// teardown must outlast it, or the immediate re-probe reads (and
		// caches) the half-deleted install as still installed.
		"kubectl wait --for=delete namespace/ate-system",
		"export KUBECONFIG=" + ShellQuote(KubeconfigPath("acme", "prod cluster", "us-west1-c")),
	} {
		if !strings.Contains(script, want) {
			t.Errorf("delete script missing %q:\n%s", want, script)
		}
	}
	if err := exec.Command("bash", "-n", "-c", script).Run(); err != nil {
		t.Errorf("delete script is not valid shell: %v\n%s", err, script)
	}
}

// The kubectl-ate install has the same constraints as the teardown — the
// managed checkout is gone by the time the user reads it — plus one of its
// own: it cannot be `go install <module>@<pin>`, which Go refuses for this
// module because its go.mod replaces k8s.io/apimachinery with a local
// third_party path. It must build from a fetched checkout instead.
func TestKubectlAteInstallStandsAlone(t *testing.T) {
	cmd := NewBuilder("/tmp/substrate-pin", true).KubectlAteInstall()
	for _, want := range []string{
		RepoURL, Commit, "mktemp -d",
		`trap 'rm -rf "$d"' EXIT`,
		"go install ./cmd/kubectl-ate",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("kubectl-ate install missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, ModulePath+"/cmd/kubectl-ate@") {
		t.Errorf("`go install module@version` is refused for a module with replace directives:\n%s", cmd)
	}
	if err := exec.Command("bash", "-n", "-c", cmd).Run(); err != nil {
		t.Errorf("kubectl-ate install is not valid shell: %v\n%s", err, cmd)
	}
}

// The variant for a user-supplied checkout cds there instead of fetching, and
// still pins the target cluster through the environment.
func TestTeardownCommandUsesAnExplicitCheckout(t *testing.T) {
	root := "/Users/John Smith/My Projects/substrate"
	cmd := NewBuilder("/tmp/substrate-pin", true).TeardownCommand(testSetup(t), root)
	for _, want := range []string{
		"cd " + ShellQuote(root),
		"CLUSTER_NAME=" + ShellQuote("substrate-test"),
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("teardown command missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "mktemp") {
		t.Errorf("an explicit checkout needs no temporary fetch:\n%s", cmd)
	}
}

// Go's %q yields a double-quoted string, which bash still expands. A cache or
// --substrate-root path containing `$` or a backtick must survive verbatim.
func TestFetchPreambleQuotesPathsSafely(t *testing.T) {
	root := filepath.Join(t.TempDir(), "a $HOME `id -u` dir")
	for _, managed := range []bool{true, false} {
		script := NewBuilder(root, managed).Bootstrap(testSetup(t)).Argv[2]
		// Run just the assignments, then ask the shell what it resolved.
		prelude, _, ok := strings.Cut(script, "\nif [ ")
		if !ok {
			prelude, _, _ = strings.Cut(script, "\ngo -C ")
			prelude = strings.Replace(prelude, "cd ", "SUBSTRATE_DIR=", 1)
		}
		out, err := exec.Command("bash", "-c", prelude+"\nprintf '%s' \"${SUBSTRATE_DIR}\"").Output()
		if err != nil {
			t.Fatalf("managed=%v: %v\n%s", managed, err, prelude)
		}
		if string(out) != root {
			t.Errorf("managed=%v: shell resolved the path to %q, want the literal %q", managed, out, root)
		}
	}
}

// The Filestore script interpolates wizard answers into gcloud invocations for
// the same reason the fetch preamble interpolates paths, and needs the same
// guarantee: whatever the user typed reaches the command as literal text.
func TestFilestoreScriptQuotesWizardAnswers(t *testing.T) {
	st := testSetup(t)
	st.ProjectID = "acme `id -u`"
	st.ClusterName = "clu'ster $HOME"
	st.Zone = "us-central1-a; id -u"

	script := NewBuilder(fakeCheckout(t), false).DeployFilestoreCSI(st).Argv[2]
	for _, answer := range []string{st.ProjectID, st.ClusterName, st.Zone} {
		quoted := ShellQuote(answer)
		if !strings.Contains(script, quoted) {
			t.Errorf("answer %q is not quoted in the script:\n%s", answer, script)
		}
		// Quoting is only worth anything if bash agrees, including for the
		// embedded single quote, which cannot be escaped inside '...'.
		out, err := exec.Command("bash", "-c", "printf '%s' "+quoted).Output()
		if err != nil {
			t.Fatalf("%q: %v", answer, err)
		}
		if string(out) != answer {
			t.Errorf("shell resolved %q to %q, want it verbatim", answer, out)
		}
	}
}

// The micro-VM script uploads assets and applies a cluster-scoped resource, so
// pointing it at the wrong cluster is not a no-op. It must target the cluster
// the wizard chose, never whatever context happens to be ambient.
func TestInstallMicroVMDepsTargetsTheChosenCluster(t *testing.T) {
	st := testSetup(t)
	st.ClusterName = "clu'ster $HOME"
	st.Zone = "us-central1-a; id -u"

	script := NewBuilder(fakeCheckout(t), false).InstallMicroVMDeps(st).Argv[2]
	for _, want := range []string{
		"gcloud container clusters get-credentials " + ShellQuote(st.ClusterName),
		"--location " + ShellQuote(st.Zone),
		"--project " + ShellQuote(st.ProjectID),
		"hack/install-microvm-deps.sh --install",
		microVMATESetup,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	if err := exec.Command("bash", "-n", "-c", script).Run(); err != nil {
		t.Errorf("script is not valid shell: %v\n%s", err, script)
	}
}

// Runs the branch the micro-VM staging step takes under real bash, with go
// and the script stubbed, in a tree with upstream's shell installer (up to
// v1.0.0-rc.1) and one without it (the pinned v1.1.0, from
// agent-substrate/substrate#2092 on).
func TestInstallMicroVMDepsBranchesOnTheTree(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	source, prebuilt := testSetup(t), prebuiltSetup(t)
	imageFlags := " --image-repo " + testImageRepo + " --image-tag " + testImageTag

	for _, tc := range []struct {
		name      string
		st        *state.Setup
		hasScript bool
		want      string
		announce  string
	}{
		{"old tree", source, true, "install-microvm-deps.sh --install", "Staging with: hack/install-microvm-deps.sh --install"},
		{"new tree", source, false, "go run ./cmd/ate-setup deploy sandboxconfig", "Staging with: " + microVMATESetup},
		{"pre-built, new tree", prebuilt, false, "go run ./cmd/ate-setup deploy sandboxconfig" + imageFlags, "Staging with: " + microVMATESetup + imageFlags},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.st.SandboxClass = state.SandboxMicroVM
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			stubs := map[string]string{filepath.Join(bin, "go"): `echo "go $*" >> calls`}
			if tc.hasScript {
				stubs[filepath.Join(dir, legacyMicroVMScript)] = `echo "install-microvm-deps.sh $*" >> calls`
			}
			for path, body := range stubs {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// Everything from the branch on: the fetch and the
			// get-credentials before it need a network.
			script := b.InstallMicroVMDeps(tc.st).Argv[2]
			script = "set -euo pipefail\n" + script[strings.Index(script, "if [ -f "+legacyMicroVMScript+" ]"):]
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("script failed: %v\n%s", err, out)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if got := strings.TrimSpace(string(calls)); got != tc.want {
				t.Errorf("ran %q, want %q", got, tc.want)
			}
			if got := strings.TrimSpace(string(out)); got != tc.announce {
				t.Errorf("printed %q, want %q", got, tc.announce)
			}
		})
	}
}

// The dry run replays the path the pinned Commit takes. v1.1.0 is past
// agent-substrate/substrate#2092, so it must announce ate-setup, with the
// image flags of a pre-built install, print the phases the checklist keys
// off (see steps.MicroVMDeps), and never mention the script.
func TestInstallMicroVMDepsDryRunFollowsThePin(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	for name, tc := range map[string]struct {
		st       *state.Setup
		announce string
	}{
		"source":    {testSetup(t), "Staging with: " + microVMATESetup},
		"pre-built": {prebuiltSetup(t), "Staging with: " + microVMATESetup + " --image-repo " + testImageRepo + " --image-tag " + testImageTag},
	} {
		t.Run(name, func(t *testing.T) {
			tc.st.SandboxClass = state.SandboxMicroVM
			lines := b.InstallMicroVMDeps(tc.st).SimLines
			if !slices.Contains(lines, tc.announce) {
				t.Errorf("dry run does not announce %q:\n%s", tc.announce, strings.Join(lines, "\n"))
			}
			out := strings.Join(lines, "\n")
			for _, want := range []string{
				"Assembling microVM assets",
				"Uploading assets to gs://" + tc.st.BucketName + "-assets/microvm-assets/",
				"Applying microvm SandboxConfig",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("dry run missing %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "install-microvm-deps") || strings.Contains(out, "kata-assets") {
				t.Errorf("dry run replays the pre-#2092 script, which the pin no longer has:\n%s", out)
			}
		})
	}
}

// From agent-substrate/substrate#2092, deploy ate-system stages micro-VM
// assets unless told otherwise. The control-plane step must keep to gVisor,
// so micro-VM stays the opt-in sandbox step and a gVisor-only install never
// needs the asset bucket.
func TestDeployAteSystemKeepsToGVisor(t *testing.T) {
	for _, st := range []*state.Setup{testSetup(t), prebuiltSetup(t)} {
		spec := NewBuilder(fakeCheckout(t), false).DeployAteSystem(st)
		if !slices.Contains(spec.Env, "ATE_INSTALL_SANDBOX_CLASSES=gvisor") {
			t.Errorf("env missing ATE_INSTALL_SANDBOX_CLASSES=gvisor:\n%v", spec.Env)
		}
		// A flag would break trees that predate it; the variable is ignored
		// there.
		if strings.Contains(spec.Argv[2], "--sandbox-classes") {
			t.Errorf("deploy ate-system passes --sandbox-classes, which older trees reject:\n%s", spec.Argv[2])
		}
	}
}

// Every ate-setup deploy replaces the install record the upgrade flow reads,
// so the micro-VM step passes the control-plane step's settings and records
// both sandbox classes.
func TestInstallMicroVMDepsKeepsTheControlPlaneSettings(t *testing.T) {
	for _, st := range []*state.Setup{testSetup(t), prebuiltSetup(t)} {
		b := NewBuilder(fakeCheckout(t), false)
		microVM := b.InstallMicroVMDeps(st).Env
		if !slices.Contains(microVM, "ATE_INSTALL_SANDBOX_CLASSES=gvisor,microvm") {
			t.Errorf("micro-VM env does not record both sandbox classes:\n%v", microVM)
		}
		for _, kv := range b.DeployAteSystem(st).Env {
			if !strings.HasPrefix(kv, "ATE_INSTALL_SANDBOX_CLASSES=") && !slices.Contains(microVM, kv) {
				t.Errorf("micro-VM env is missing the control-plane setting %q", kv)
			}
		}
	}
}

// The assets are executed by the cluster's nodes, not by the workstation
// running the wizard, and they land in the project's GCS bucket, not in a
// kind-local one. Both are the script's inputs rather than its defaults, so
// an inherited ARCH or ATE_INSTALL_KIND from the operator's shell would
// silently produce a broken install.
//
// The upload itself must not use gcloud's parallel composite uploads: on a
// workstation with context-aware access enabled their worker processes fail
// on the client certificate file, and the step dies after the download with
// the SandboxConfig never applied (#111).
func TestMicroVMDepsPinArchAndStagingTarget(t *testing.T) {
	st := testSetup(t)
	st.SandboxClass = state.SandboxMicroVM
	st.MicroVMDeployed = true
	b := NewBuilder(fakeCheckout(t), false)

	for _, spec := range []execx.Spec{b.InstallMicroVMDeps(st), b.DeployDemo(st, "counter")} {
		for _, want := range []string{
			"ARCH=amd64",
			"ATE_INSTALL_KIND=false",
			"CLOUDSDK_STORAGE_PARALLEL_COMPOSITE_UPLOAD_ENABLED=False",
		} {
			if !slices.Contains(spec.Env, want) {
				t.Errorf("%s: env missing %q:\n%v", spec.Label, want, spec.Env)
			}
		}
	}
}

// A developer who sourced .ate-dev-env.sh has KUBECTL_CONTEXT exported, and
// every spec inherits it. ate-setup would take it over CLUSTER_NAME — skip
// get-credentials and install into, or delete from, whatever cluster it
// names — and the scripts would pass it as --context into a throwaway
// KUBECONFIG that does not have it. Every spec and pasted command that
// reaches either must blank it, and the blank must win at exec time.
func TestSpecsBlankAnInheritedKubectlContext(t *testing.T) {
	t.Setenv("KUBECTL_CONTEXT", "gke_dev_some-other-cluster")
	st := testSetup(t)
	micro := testSetup(t)
	micro.SandboxClass = state.SandboxMicroVM
	micro.MicroVMDeployed = true
	b := NewBuilder(fakeCheckout(t), false)

	for _, spec := range []execx.Spec{
		b.Bootstrap(st),
		b.DeployAteSystem(st),
		b.DeployDemo(st, "counter"),
		b.DeployFilestoreCSI(st),
		b.InstallMicroVMDeps(micro),
		b.DeployDemo(micro, "counter"),
	} {
		if !slices.Contains(spec.Env, "KUBECTL_CONTEXT=") {
			t.Errorf("%s: env does not blank KUBECTL_CONTEXT:\n%v", spec.Label, spec.Env)
		}
	}

	// Env is layered over os.Environ(), so the blank has to be the value the
	// child actually sees, not just an entry in the slice.
	probe := execx.Spec{
		Argv: []string{"bash", "-c", `printf '[%s]' "${KUBECTL_CONTEXT-unset}"`},
		Env:  b.DeployAteSystem(st).Env,
	}
	var out strings.Builder
	for ev := range (&execx.Real{}).Start(context.Background(), probe) {
		if ev.Done && ev.Err != nil {
			t.Fatalf("probe failed: %v", ev.Err)
		}
		out.WriteString(ev.Line)
	}
	if got := out.String(); got != "[]" {
		t.Errorf("child saw KUBECTL_CONTEXT=%s, want it blank", got)
	}

	del := b.DeleteAteSystem("acme", "substrate-test", "us-west1-c", false)
	for name, cmd := range map[string]string{
		"teardown":          b.TeardownCommand(st, ""),
		"explicit teardown": b.TeardownCommand(st, "/tmp/substrate"),
		"delete":            del.Argv[len(del.Argv)-1],
	} {
		if !strings.Contains(cmd, "KUBECTL_CONTEXT= NO_DEV_ENV=1 go run ./cmd/ate-setup delete ate-system") {
			t.Errorf("%s command does not blank KUBECTL_CONTEXT for ate-setup:\n%s", name, cmd)
		}
	}
}

// A dry run leaves out the lines of a skipped gateway: no step for the
// credential provider without atenet-egress, and no atenet-router pod
// without the router.
func TestDryRunFollowsTheGatewaySkips(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	for _, tc := range []struct {
		name           string
		router, egress bool
	}{
		{"neither", false, false},
		{"router", true, false},
		{"egress", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testSetup(t)
			st.NoAtenetRouter, st.NoAtenetEgress = tc.router, tc.egress
			deploy := strings.Join(b.DeployAteSystem(st).SimLines, "\n")
			if got := strings.Contains(deploy, "deploy_k8s_credential_provider"); got == tc.egress {
				t.Errorf("deploy prints the credential provider step: %v, with the egress skip %v:\n%s", got, tc.egress, deploy)
			}
			pods := strings.Join(b.Verify(st).SimLines, "\n")
			if got := strings.Contains(pods, "atenet-router-"); got == tc.router {
				t.Errorf("verify lists an atenet-router pod: %v, with the router skip %v:\n%s", got, tc.router, pods)
			}
		})
	}
}

func TestDeployDemoMicroVMAndNextSteps(t *testing.T) {
	st := testSetup(t)
	st.SandboxClass = state.SandboxMicroVM
	b := NewBuilder(fakeCheckout(t), false)

	// When MicroVM was chosen but assets were NOT staged, DeployDemo and
	// NextSteps must fall back to the gVisor counter demo.
	unstagedSpec := b.DeployDemo(st, "counter")
	if !strings.Contains(unstagedSpec.Argv[2], "go run ./cmd/ate-setup deploy demo "+ShellQuote("counter")) {
		t.Errorf("unstaged micro-VM should fall back to gVisor counter demo, got:\n%s", unstagedSpec.Argv[2])
	}
	_, unstagedSteps := b.NextSteps(st)
	if !strings.Contains(strings.Join(unstagedSteps, "\n"), "-a ate-demo-counter --template counter") {
		t.Errorf("unstaged micro-VM NextSteps should target ate-demo-counter, got:\n%v", unstagedSteps)
	}

	// Once staged, DeployDemo runs the counter-microvm demo (through
	// ate-setup where the tree has it, install-ate.sh otherwise), and
	// NextSteps targets ate-demo-counter-microvm.
	st.MicroVMDeployed = true
	stagedSpec := b.DeployDemo(st, "counter")
	for _, want := range []string{
		"go run ./cmd/ate-setup deploy demo counter-microvm",
		"./hack/install-ate.sh --deploy-demo-counter-microvm",
	} {
		if !strings.Contains(stagedSpec.Argv[2], want) {
			t.Errorf("staged micro-VM DeployDemo missing %q:\n%s", want, stagedSpec.Argv[2])
		}
	}
	_, stagedSteps := b.NextSteps(st)
	joined := strings.Join(stagedSteps, "\n")
	if want := "kubectl ate create actor my-counter-1 -a ate-demo-counter-microvm --template counter-microvm"; !strings.Contains(joined, want) {
		t.Errorf("staged micro-VM NextSteps missing %q:\n%s", want, joined)
	}

	// On a pre-built install (even if ImageTag carries a digest), DeployDemo
	// resolves a per-image digest and edits templates portably with sed -i.bak.
	prebuilt := prebuiltSetup(t)
	prebuilt.SandboxClass = state.SandboxMicroVM
	prebuilt.MicroVMDeployed = true
	prebuilt.ImageTag = "v0.1.0-gke.1@sha256:" + strings.Repeat("ab", 32)
	prebuiltScript := b.DeployDemo(prebuilt, "counter").Argv[2]
	for _, want := range []string{
		"ATEOM_REF=" + ShellQuote(testImageRepo+"/ateom-microvm:v0.1.0-gke.1"),
		"COUNTER_REF=" + ShellQuote(testImageRepo+"/counter:v0.1.0-gke.1"),
		`ATEOM_DIGEST=$(go run github.com/google/go-containerregistry/cmd/crane@v0.21.7 digest "${ATEOM_REF}")`,
		`COUNTER_DIGEST=$(go run github.com/google/go-containerregistry/cmd/crane@v0.21.7 digest "${COUNTER_REF}")`,
		`sed -i.bak "s|ko://github.com/agent-substrate/substrate/cmd/ateom-microvm|${ATEOM_REF}@${ATEOM_DIGEST}|g"`,
		`sed -i.bak "s|ko://github.com/agent-substrate/substrate/demos/counter|${COUNTER_REF}@${COUNTER_DIGEST}|g"`,
		"trap 'exit 130' INT TERM",
	} {
		if !strings.Contains(prebuiltScript, want) {
			t.Errorf("pre-built micro-VM DeployDemo script missing %q:\n%s", want, prebuiltScript)
		}
	}
	// ImageRepo is free text; a GCR/Artifact Registry-only lookup would
	// fail the demo for any other registry.
	if strings.Contains(prebuiltScript, "gcloud container images describe") {
		t.Errorf("pre-built micro-VM DeployDemo must resolve digests registry-neutrally, got:\n%s", prebuiltScript)
	}
	if err := exec.Command("bash", "-n", "-c", prebuiltScript).Run(); err != nil {
		t.Errorf("pre-built micro-VM DeployDemo script is not valid shell: %v\n%s", err, prebuiltScript)
	}
}

// The pre-built micro-VM demo rewrites two tracked templates in place. They
// must come back from the .bak copies sed made — never `git checkout`, which
// would discard a --substrate-root user's uncommitted edits — and a killed
// run's leftovers must be restored before the next run edits anything, on
// the source path too.
func TestMicroVMDemoRestoresTemplatesFromBackups(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	source := testSetup(t)
	source.SandboxClass = state.SandboxMicroVM
	source.MicroVMDeployed = true
	prebuilt := prebuiltSetup(t)
	prebuilt.SandboxClass = state.SandboxMicroVM
	prebuilt.MicroVMDeployed = true

	for name, st := range map[string]*state.Setup{"source": source, "pre-built": prebuilt} {
		script := b.DeployDemo(st, "counter").Argv[2]
		if strings.Contains(script, "git checkout") {
			t.Errorf("%s: templates must not be restored from git:\n%s", name, script)
		}
		restore := strings.Index(script, "\nrestore_demo_templates\n")
		demo := strings.Index(script, "./hack/install-ate.sh --deploy-demo-counter-microvm")
		if restore < 0 || demo < 0 || restore > demo {
			t.Errorf("%s: leftover templates are not restored before the demo runs:\n%s", name, script)
		}
		if sed := strings.Index(script, "sed -i.bak"); sed >= 0 && sed < restore {
			t.Errorf("%s: templates are edited before leftovers are restored:\n%s", name, script)
		}
	}
	prebuiltScript := b.DeployDemo(prebuilt, "counter").Argv[2]
	if !strings.Contains(prebuiltScript, "trap restore_demo_templates EXIT") {
		t.Errorf("pre-built: the EXIT trap does not restore from the backups:\n%s", prebuiltScript)
	}
	if strings.Contains(prebuiltScript, "rm -f "+demoPoolTemplate+".bak") {
		t.Errorf("pre-built: the backups are deleted before the trap can restore from them:\n%s", prebuiltScript)
	}
}

// Runs the restore helper and the rewrite the demo uses under real bash and
// sed: a killed run's leftover is undone first, and a user's uncommitted edit
// survives the rewrite-and-restore round trip.
func TestRestoreDemoTemplatesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "demos", "counter"), 0o755); err != nil {
		t.Fatal(err)
	}
	pool := filepath.Join(dir, demoPoolTemplate)
	const original = "image: ko://github.com/agent-substrate/substrate/cmd/ateom-microvm # user edit\n"
	// A previous run was SIGKILLed after its sed: the template carries the
	// old digest and the .bak holds the user's file.
	if err := os.WriteFile(pool, []byte("image: repo/ateom-microvm:old@sha256:old # user edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pool+".bak", []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	script := strings.Join(append(append([]string{"set -euo pipefail"}, restoreDemoTemplates...),
		"(",
		"  trap restore_demo_templates EXIT",
		`  sed -i.bak "s|ko://github.com/agent-substrate/substrate/cmd/ateom-microvm|repo/ateom-microvm:new@sha256:new|g" `+demoPoolTemplate,
		"  cp "+demoPoolTemplate+" seen",
		")",
	), "\n")
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}

	if seen, _ := os.ReadFile(filepath.Join(dir, "seen")); !strings.Contains(string(seen), "sha256:new") {
		t.Errorf("the demo saw %q, want the new digest (the leftover was not restored first)", seen)
	}
	if got, _ := os.ReadFile(pool); string(got) != original {
		t.Errorf("template after the run = %q, want the user's file %q", got, original)
	}
	if _, err := os.Stat(pool + ".bak"); !os.IsNotExist(err) {
		t.Errorf("backup left behind after the run (err=%v)", err)
	}
}

// A tree whose ate-setup has counter-microvm (upstream v0.2.0 and main)
// deploys the micro-VM demo through it, as the gVisor demo does, so it
// survives install-ate.sh's removal upstream; only older trees, the pinned
// Commit among them, fall back to install-ate.sh. On a pre-built install
// ate-setup gets the image flags and resolves digests itself, and nothing of
// the fallback's crane/sed/ko.local rewrite reaches it.
func TestMicroVMDemoPrefersAteSetup(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	source := testSetup(t)
	source.SandboxClass = state.SandboxMicroVM
	source.MicroVMDeployed = true
	prebuilt := prebuiltSetup(t)
	prebuilt.SandboxClass = state.SandboxMicroVM
	prebuilt.MicroVMDeployed = true
	imageFlags := " --image-repo " + ShellQuote(testImageRepo) + " --image-tag " + ShellQuote(testImageTag)

	for name, tc := range map[string]struct {
		st           *state.Setup
		ateSetup     string
		fallbackOnly []string
	}{
		"source":    {source, "go run ./cmd/ate-setup deploy demo counter-microvm\n", nil},
		"pre-built": {prebuilt, "go run ./cmd/ate-setup deploy demo counter-microvm" + imageFlags + "\n", []string{craneDigest, "sed -i.bak", "export KO_DOCKER_REPO=ko.local"}},
	} {
		spec := b.DeployDemo(tc.st, "counter")
		script := spec.Argv[2]
		check := strings.Index(script, "if [ -d "+counterMicroVMDemoDir+" ]; then\n")
		ateSetup := strings.Index(script, tc.ateSetup)
		elseAt := strings.Index(script, "\nelse\n")
		fallback := strings.Index(script, "./hack/install-ate.sh --deploy-demo-counter-microvm")
		restore := strings.Index(script, "\nrestore_demo_templates\n")
		if check < 0 || ateSetup < check || elseAt < ateSetup || fallback < elseAt {
			t.Errorf("%s: want `if [ -d %s ]` → %q → else → install-ate.sh:\n%s", name, counterMicroVMDemoDir, tc.ateSetup, script)
		}
		if restore < 0 || restore > check {
			t.Errorf("%s: leftover templates are not restored before either branch reads them:\n%s", name, script)
		}
		for _, want := range tc.fallbackOnly {
			if at := strings.Index(script, want); at < elseAt {
				t.Errorf("%s: %q must only run in the install-ate.sh fallback:\n%s", name, want, script)
			}
		}
		if slices.Contains(spec.Env, "KO_DOCKER_REPO=ko.local") {
			t.Errorf("%s: KO_DOCKER_REPO=ko.local is in the step env, where ate-setup sees it:\n%v", name, spec.Env)
		}
		// Display is fixed before the tree is inspected, so it must not
		// name one branch as the command that runs; each branch announces
		// itself instead.
		if strings.HasPrefix(spec.Display, "go run") || strings.HasPrefix(spec.Display, "./hack") {
			t.Errorf("%s: display names one branch as the command: %q", name, spec.Display)
		}
		if !spec.DisplayIsSummary {
			t.Errorf("%s: the step title is not marked as a summary, so it is shown as a command", name)
		}
		for _, want := range []string{
			"then\n  echo 'Deploying with: go run ./cmd/ate-setup deploy demo counter-microvm'\n",
			"else\n  echo 'Deploying with: hack/install-ate.sh --deploy-demo-counter-microvm'\n",
		} {
			if !strings.Contains(script, want) {
				t.Errorf("%s: script does not announce its branch with %q:\n%s", name, want, script)
			}
		}
		if err := exec.Command("bash", "-n", "-c", script).Run(); err != nil {
			t.Errorf("%s: script is not valid shell: %v\n%s", name, err, script)
		}
	}
}

// Runs the branch the micro-VM demo takes under real bash, with go and
// install-ate.sh stubbed, in a tree with and without ate-setup's
// counter-microvm demo.
func TestMicroVMDemoBranchesOnTheTree(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	source := testSetup(t)
	source.SandboxClass = state.SandboxMicroVM
	source.MicroVMDeployed = true
	prebuilt := prebuiltSetup(t)
	prebuilt.SandboxClass = state.SandboxMicroVM
	prebuilt.MicroVMDeployed = true

	const viaAteSetup = "Deploying with: go run ./cmd/ate-setup deploy demo counter-microvm"
	const viaInstallAte = "Deploying with: hack/install-ate.sh --deploy-demo-counter-microvm"
	for _, tc := range []struct {
		name     string
		st       *state.Setup
		hasDemo  bool
		want     string
		announce string
	}{
		{"source, new tree", source, true, "go run ./cmd/ate-setup deploy demo counter-microvm KO=unset", viaAteSetup},
		{"source, old tree", source, false, "install-ate.sh --deploy-demo-counter-microvm", viaInstallAte},
		{"pre-built, new tree", prebuilt, true, "go run ./cmd/ate-setup deploy demo counter-microvm --image-repo " + testImageRepo + " --image-tag " + testImageTag + " KO=unset", viaAteSetup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			for path, body := range map[string]string{
				filepath.Join(bin, "go"):                     `echo "go $* KO=${KO_DOCKER_REPO-unset}" >> calls`,
				filepath.Join(dir, "hack", "install-ate.sh"): `echo "install-ate.sh $*" >> calls`,
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hasDemo {
				if err := os.MkdirAll(filepath.Join(dir, counterMicroVMDemoDir), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// Everything from the restore helper on: the fetch and the
			// get-credentials before it need a network.
			script := b.DeployDemo(tc.st, "counter").Argv[2]
			script = "set -euo pipefail\n" + script[strings.Index(script, "restore_demo_templates() {"):]
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("script failed: %v\n%s", err, out)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if got := strings.TrimSpace(string(calls)); got != tc.want {
				t.Errorf("ran %q, want %q", got, tc.want)
			}
			if got := strings.TrimSpace(string(out)); got != tc.announce {
				t.Errorf("printed %q, want %q", got, tc.announce)
			}
		})
	}
}

// inTree splices its argument into a bash script, so every value a caller
// puts in that argument has to be quoted. Today's only demo name is a
// literal; this keeps the seam closed if one ever comes from the user.
func TestDeployDemoQuotesTheDemoName(t *testing.T) {
	script := NewBuilder("/tmp/substrate-pin", true).DeployDemo(testSetup(t), "counter; id -u").Argv[2]
	if strings.Contains(script, "deploy demo counter; id -u") {
		t.Errorf("demo name reaches bash unquoted:\n%s", script)
	}
	if !strings.Contains(script, "deploy demo "+ShellQuote("counter; id -u")) {
		t.Errorf("demo name is not quoted:\n%s", script)
	}
}

// Two wizards racing must not leave a marked-complete tree that is empty.
func TestEnsureStagesUnderAUniquePath(t *testing.T) {
	script := NewBuilder("/tmp/substrate-pin", true).Bootstrap(testSetup(t)).Argv[2]

	if strings.Contains(script, `STAGE="${SUBSTRATE_DIR}.partial"`) {
		t.Errorf("the staging path is shared between concurrent runs:\n%s", script)
	}
	if !strings.Contains(script, `STAGE=$(mktemp -d "${SUBSTRATE_DIR}.partial.XXXXXX")`) {
		t.Errorf("the stage is not a per-process mktemp path:\n%s", script)
	}
	// The stage still has to be a sibling, or the publishing rename would
	// cross a filesystem and stop being atomic.
	if !strings.Contains(script, `mkdir -p "$(dirname "${SUBSTRATE_DIR}")"`) {
		t.Errorf("mktemp has no parent directory to stage in:\n%s", script)
	}
	// A run that dies between mktemp and the rename must not strand the
	// stage, since nothing else knows its name. The EXIT trap alone is not
	// enough: bash skips it entirely when it dies on an untrapped signal,
	// which is the Ctrl-C case.
	if !strings.Contains(script, `trap 'rm -rf "${STAGE}"' EXIT`) {
		t.Errorf("an interrupted fetch leaks its staging directory:\n%s", script)
	}
	if !strings.Contains(script, `trap 'exit 130' INT TERM`) {
		t.Errorf("a signalled fetch never reaches its EXIT trap:\n%s", script)
	}
	// And if a concurrent run published first, renaming onto its tree would
	// nest the stage inside it rather than replace it.
	if !strings.Contains(script, `rm -rf "${STAGE}"`+"\n    else") {
		t.Errorf("the loser of a publish race must discard its stage:\n%s", script)
	}
	// The pre-publish check cannot be atomic with the mv, so the loser of
	// that residual window has to mop up the stage the mv nested inside the
	// winner's tree.
	if !strings.Contains(script, `rm -rf "${SUBSTRATE_DIR}/${STAGE##*/}"`) {
		t.Errorf("a stage nested by a lost publish race is never reclaimed:\n%s", script)
	}
}

// The first run to finish must not tidy away the tree — or the in-flight
// stage — of a second run that is still installing.
func TestCleanupSparesEntriesOfLiveRuns(t *testing.T) {
	base := t.TempDir()
	mkdir := func(parts ...string) string {
		p := filepath.Join(parts...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ours := mkdir(base, treePrefix+"ourc0mm1t")
	theirs := mkdir(base, treePrefix+"theirc0mm1t")

	// The concurrent run locks its tree first, then stages its fetch — the
	// same order main() and the fetch preamble use.
	other := NewBuilder(theirs, true)
	other.Lock()
	if other.lock == nil {
		t.Skip("advisory locks unsupported on this platform")
	}
	t.Cleanup(func() { other.lock.Close() })
	theirStage := mkdir(base, treePrefix+"theirc0mm1t"+stageInfix+"aB3xQ1")

	b := NewBuilder(ours, true)
	b.Lock()
	if err := b.Cleanup(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(ours); !os.IsNotExist(err) {
		t.Errorf("our own tree should have been removed")
	}
	for _, kept := range []string{theirs, theirStage} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("cleanup deleted %s out from under a live run: %v", kept, err)
		}
	}
}

// A fetch killed outright runs no traps and nothing else knows its mktemp
// name, so the next run of the installer sweeps orphaned stages up front —
// waiting for a successful install would keep ~185MB around indefinitely.
func TestLockReclaimsOrphanedStages(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, treePrefix+"abc123456789")
	orphan := filepath.Join(base, treePrefix+"abc123456789"+stageInfix+"dEadPr")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}

	NewBuilder(root, true).Lock()

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("an orphaned stage survived the startup sweep")
	}
}

// A user-supplied tree must be used as-is, never overwritten by a fetch.
func TestEnsureLeavesAnExplicitCheckoutAlone(t *testing.T) {
	b := NewBuilder(fakeCheckout(t), false)
	script := b.Bootstrap(testSetup(t)).Argv[2]

	if strings.Contains(script, "git ") {
		t.Errorf("an explicit checkout must not be fetched over:\n%s", script)
	}
	if !strings.Contains(script, "cd "+ShellQuote(b.Root)) {
		t.Errorf("script does not cd into the explicit checkout:\n%s", script)
	}
}

// git checks files out in path order, so an interrupted fetch can leave go.mod
// behind without the rest of the tree. Only the marker proves completeness.
func TestFetchedRequiresTheCompletionMarker(t *testing.T) {
	partial := fakeCheckout(t)
	if Fetched(partial, true) {
		t.Error("a managed checkout without its marker must not count as fetched")
	}
	// A user-supplied tree never carries a marker and must still be usable.
	if !Fetched(partial, false) {
		t.Error("an explicit checkout should be usable as-is")
	}
	if err := os.WriteFile(filepath.Join(partial, CompleteMarker), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !Fetched(partial, true) {
		t.Error("a marked checkout must count as fetched")
	}
}

// testImageRepo and testImageTag stand in for a published image set. No
// registry is published by default, so a pre-built install always names one.
const (
	testImageRepo = "registry.example.com/substrate"
	testImageTag  = "v0.6.0"
)

func testSetup(t *testing.T) *state.Setup {
	t.Helper()
	st := state.NewSetup()
	st.ProjectID = "acme"
	st.ProjectNumber = "42"
	if err := st.ApplyProjectDefaults(); err != nil {
		t.Fatalf("ApplyProjectDefaults: %v", err)
	}
	return st
}

// The fetch has to produce a usable checkout of exactly the commit asked for,
// and refuse to write into a directory that already holds one.
func TestFetchTreeChecksOutTheCommit(t *testing.T) {
	origin := filepath.Join(t.TempDir(), "origin")
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", origin}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	run("init", "-q")
	run("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first")
	if err := os.WriteFile(filepath.Join(origin, "go.mod"), []byte("module example.com/substrate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "go.mod")
	run("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "second")
	want := run("rev-parse", "HEAD")

	dir := filepath.Join(t.TempDir(), "tree")
	if err := fetchTree(context.Background(), dir, origin, want); err != nil {
		t.Fatalf("fetchTree: %v", err)
	}
	got, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse in the fetched tree: %v", err)
	}
	if strings.TrimSpace(string(got)) != want {
		t.Errorf("fetched tree is at %s, want %s", got, want)
	}
	if !isCheckout(dir) {
		t.Errorf("fetched tree has no go.mod")
	}
	if _, err := os.Stat(filepath.Join(dir, CompleteMarker)); err != nil {
		t.Errorf("a fetched tree should carry the completion marker: %v", err)
	}
	if status, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); err != nil || len(status) != 0 {
		t.Errorf("the marker must not dirty the tree (%v):\n%s", err, status)
	}
	if err := fetchTree(context.Background(), dir, origin, want); err == nil {
		t.Errorf("fetching over an existing checkout should be refused")
	}
	// An interrupted checkout has go.mod and little else; it is refused with
	// a way out, not mistaken for a tree.
	partial := filepath.Join(t.TempDir(), "partial")
	if err := os.MkdirAll(partial, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fetchTree(context.Background(), partial, origin, want); err == nil || !strings.Contains(err.Error(), "remove it") {
		t.Errorf("a partial tree should be refused with instructions, got %v", err)
	}
}

func TestBuilderEnvCarriesTheDevEnvContract(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	b.SetupGCP = "/src/substrate-gke/tools/setup-gcp"
	spec := b.Bootstrap(testSetup(t))

	for _, want := range []string{
		"PROJECT_ID=acme",
		"PROJECT_NUMBER=42",
		"CLUSTER_NAME=substrate-test",
		"CLUSTER_LOCATION=us-west1-c",
		"GCE_REGION=us-west1",
		"BUCKET_NAME=ate-snapshots-acme-substrate-test-us-west1-c",
		"KO_DOCKER_REPO=us-west1-docker.pkg.dev/acme/ate-images",
		"NO_DEV_ENV=1",
		"VERSION=substrate-" + ShortCommit(),
	} {
		if !slices.Contains(spec.Env, want) {
			t.Errorf("Bootstrap env missing %q", want)
		}
	}
	// setup-gcp runs from this repository, not from the Substrate checkout,
	// but only after the checkout is fetched.
	script := spec.Argv[2]
	run := "go -C '/src/substrate-gke/tools/setup-gcp' run . bootstrap"
	if !strings.Contains(script, run) {
		t.Errorf("unexpected argv: %v", spec.Argv)
	}
	if strings.Contains(script, "./tools/setup-gcp") {
		t.Errorf("Bootstrap must not run the checkout's tools/setup-gcp: %v", spec.Argv)
	}
	if strings.Index(script, `cd "${SUBSTRATE_DIR}"`) > strings.Index(script, run) {
		t.Errorf("Bootstrap must fetch the checkout before running setup-gcp: %v", spec.Argv)
	}
}

// writeMainModule creates dir as a Go main module with the given module path.
func writeMainModule(t *testing.T, dir, module string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":  "module " + module + "\n\ngo 1.26.4\n",
		"main.go": "package main\n\nfunc main() {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFindSetupGCP(t *testing.T) {
	repo := t.TempDir()
	tool := filepath.Join(repo, SetupGCPPath)
	writeMainModule(t, tool, "github.com/ai-on-gke/substrate-gke/tools/setup-gcp")
	installer := filepath.Join(repo, "installer")
	if err := os.MkdirAll(installer, 0o755); err != nil {
		t.Fatal(err)
	}

	// From installer/ (go run . / make run) and from bin/ (make build), with
	// an unrelated first start such as a go-build temp dir.
	for _, starts := range [][]string{
		{installer},
		{t.TempDir(), filepath.Join(repo, "bin")},
	} {
		got, err := FindSetupGCP("", starts...)
		if err != nil || got != tool {
			t.Errorf("FindSetupGCP(%v) = %q, %v; want %q", starts, got, err, tool)
		}
	}

	if got, err := FindSetupGCP(tool); err != nil || got != tool {
		t.Errorf("explicit FindSetupGCP = %q, %v; want %q", got, err, tool)
	}
	if _, err := FindSetupGCP(installer); err == nil {
		t.Error("explicit path without the module must fail")
	}
	if _, err := FindSetupGCP("", t.TempDir()); err == nil {
		t.Error("search outside a checkout must fail")
	}
	// A binary run from its own directory searches from the same place
	// twice; the message names it once.
	outside := t.TempDir()
	if _, err := FindSetupGCP("", outside, outside); err == nil || strings.Count(err.Error(), outside) != 1 {
		t.Errorf("FindSetupGCP(%q, %q) = %v; want an error naming the directory once", outside, outside, err)
	}

	// This repository's own copy must pass the check, from this package's
	// directory just as from installer/.
	real, err := filepath.Abs(filepath.Join("..", "..", "..", SetupGCPPath))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := FindSetupGCP("", "."); err != nil || got != real {
		t.Errorf("FindSetupGCP from this repository = %q, %v; want %q", got, err, real)
	}
}

// The completion screen's verify runs in a log panel that wraps lines at
// its width, so the listing has to be the default columns: -o wide's node
// names and IPs made every row wrap mid-field even at 110 columns.
// The listing is the last line of a script that first points kubectl at the
// installer's kubeconfig, and the display is that line, the command the user
// would type.
func TestVerifyListsDefaultColumns(t *testing.T) {
	b := NewBuilder(t.TempDir(), true)
	spec := b.Verify(testSetup(t))
	lines := strings.Split(spec.Argv[len(spec.Argv)-1], "\n")
	if got := lines[len(lines)-1]; strings.Contains(got, "wide") || got != spec.Display {
		t.Errorf("verify runs %q but displays %q", got, spec.Display)
	}
}

// Review question: does FindSetupGCP accept any Go main module? installer/
// also has a go.mod and a main.go, and Bootstrap would then run
// `go -C installer run . bootstrap`, relaunching the installer instead of
// provisioning. Only the setup-gcp module may pass, explicitly or found by
// the upward search.
func TestFindSetupGCPRejectsOtherMainModules(t *testing.T) {
	repo := t.TempDir()
	installer := filepath.Join(repo, "installer")
	writeMainModule(t, installer, "github.com/ai-on-gke/substrate-gke/installer")
	if got, err := FindSetupGCP(installer); err == nil {
		t.Errorf("FindSetupGCP(%q) = %q, want an error: it is the installer module, not setup-gcp", installer, got)
	}

	// A directory at the setup-gcp path holding some other main module.
	impostor := filepath.Join(t.TempDir(), "checkout")
	writeMainModule(t, filepath.Join(impostor, SetupGCPPath), "example.com/other")
	if got, err := FindSetupGCP("", impostor); err == nil {
		t.Errorf("FindSetupGCP search accepted %q, which holds module example.com/other", got)
	}
}

// The module line may use a tab separator, quote the path, or carry a
// trailing comment; only the path itself decides whether it is setup-gcp.
func TestFindSetupGCPModuleLineForms(t *testing.T) {
	tests := []struct {
		line string
		want bool
	}{
		{"module github.com/x/tools/setup-gcp", true},
		{"module\tgithub.com/x/tools/setup-gcp", true},
		{`module "github.com/x/tools/setup-gcp"`, true},
		{"module github.com/x/tools/setup-gcp // fork", true},
		{"module github.com/x/installer // tools/setup-gcp", false},
		{"module github.com/x/tools/setup-gcp-extra", false},
	}
	for _, tt := range tests {
		dir := t.TempDir()
		files := map[string]string{
			"go.mod":  tt.line + "\n\ngo 1.26.4\n",
			"main.go": "package main\n\nfunc main() {}\n",
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		_, err := FindSetupGCP(dir)
		if got := err == nil; got != tt.want {
			t.Errorf("FindSetupGCP with go.mod line %q accepted = %v, want %v (err: %v)", tt.line, got, tt.want, err)
		}
	}
}

// Review question: does Bootstrap still export the deprecated
// GVISOR_NODE_MACHINE_TYPE? setup-gcp now lives in this repository and reads
// NODE_MACHINE_TYPE, warning on every run that sees only the old name. No
// other consumer of the environment reads the old name: upstream ate-setup
// on release-0.2 and main does not reference either variable.
func TestBootstrapEnvUsesNodeMachineType(t *testing.T) {
	st := testSetup(t)
	st.MachineType = "c3-standard-8"
	spec := NewBuilder("/tmp/substrate-pin", true).Bootstrap(st)
	if !slices.Contains(spec.Env, "NODE_MACHINE_TYPE=c3-standard-8") {
		t.Errorf("Bootstrap env lacks NODE_MACHINE_TYPE=c3-standard-8: %v", spec.Env)
	}
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, "GVISOR_NODE_MACHINE_TYPE=") {
			t.Errorf("Bootstrap env still exports the deprecated %s", kv)
		}
	}
}

// Review question: is Bootstrap's Display a command that works where it is
// shown? The step runs from the Substrate checkout, so a Display relative to
// this repository names the checkout's own (stale or missing) copy if
// replayed there. Display must name the resolved setup-gcp directory, and
// running it must not depend on the working directory.
func TestBootstrapDisplayNamesTheResolvedSetupGCP(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	b.SetupGCP = "/home/dev/substrate-gke/tools/setup-gcp"
	spec := b.Bootstrap(testSetup(t))
	if !strings.Contains(spec.Display, b.SetupGCP) {
		t.Errorf("Bootstrap Display %q does not name the resolved setup-gcp directory %q", spec.Display, b.SetupGCP)
	}
	if strings.Contains(spec.Display, "-C "+SetupGCPPath) || strings.Contains(spec.Display, "./"+SetupGCPPath) {
		t.Errorf("Bootstrap Display %q is relative to this repository, but the step runs in the Substrate checkout", spec.Display)
	}
}

// Bootstrap compares an existing cluster's network, subnetwork and Dataplane
// V2 setting with the ones it is handed and warns on each difference, and the
// defaults match few real clusters: GKE now gives many their own
// gke-<name>-subnet-<hash> subnet. So an existing cluster is handed its own
// values, and ENABLE_DATAPLANE_V2 is explicit either way, since bootstrap
// registers no flag for it and otherwise expects true. A new cluster still
// gets the user's choices, not an abandoned selection's.
func TestBootstrapIsHandedAnExistingClustersOwnNetwork(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)

	existing := testSetup(t)
	existing.ClusterIsNew = false
	existing.ClusterNetwork = "default"
	existing.ClusterSubnetwork = "gke-prod-subnet-55edbf1e"
	existing.ClusterDataplaneV2 = false
	env := b.Bootstrap(existing).Env
	for _, want := range []string{"NETWORK=default", "SUBNETWORK=gke-prod-subnet-55edbf1e", "ENABLE_DATAPLANE_V2=false"} {
		if !slices.Contains(env, want) {
			t.Errorf("existing cluster: bootstrap env missing %q", want)
		}
	}

	created := testSetup(t)
	created.ClusterIsNew = true
	created.Subnetwork = "my-subnet"
	created.ClusterSubnetwork = "left-over-from-an-abandoned-selection"
	env = b.Bootstrap(created).Env
	for _, want := range []string{"SUBNETWORK=my-subnet", "ENABLE_DATAPLANE_V2=true"} {
		if !slices.Contains(env, want) {
			t.Errorf("new cluster: bootstrap env missing %q", want)
		}
	}
}

// Bootstrap reads the target release and channel only from the environment.
// Drop the version and a new cluster gets its channel's default, which on
// Regular is below the floor the installer enforces; drop the channel and it
// lands on Regular, which does not offer the default 1.37 at all.
func TestBuilderEnvCarriesTheClusterVersionAndChannel(t *testing.T) {
	st := testSetup(t)
	spec := NewBuilder("/tmp/substrate-pin", true).Bootstrap(st)

	// Both, always: without the channel a new cluster lands on Regular,
	// which does not offer the default 1.37.
	for _, want := range []string{"CLUSTER_VERSION=" + st.ClusterVersion, "RELEASE_CHANNEL=" + st.ReleaseChannel} {
		if !slices.Contains(spec.Env, want) {
			t.Errorf("Bootstrap env missing %q: %v", want, spec.Env)
		}
	}
	if st.ReleaseChannel != state.DefaultReleaseChannel {
		t.Errorf("test setup channel = %q, want the default %q", st.ReleaseChannel, state.DefaultReleaseChannel)
	}
}

func TestDeploySpecs(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	st := testSetup(t)

	deploy := b.DeployAteSystem(st)
	if !strings.Contains(deploy.Argv[2], "go run ./cmd/ate-setup deploy ate-system") {
		t.Errorf("deploy argv = %v", deploy.Argv)
	}
	// The script cds into the checkout itself, so Dir must stay unset — the
	// tree may not exist yet when the command starts.
	if deploy.Dir != "" {
		t.Errorf("deploy must not pin Dir to the checkout, got %q", deploy.Dir)
	}

	demo := b.DeployDemo(st, "counter")
	if !strings.Contains(demo.Argv[2], "deploy demo "+ShellQuote("counter")) {
		t.Errorf("demo argv = %v", demo.Argv)
	}
	// Display is for the user to read, not for a shell to run.
	if demo.Display != "go run ./cmd/ate-setup deploy demo counter" || demo.DisplayIsSummary {
		t.Errorf("demo display = %q (summary %v), want the command itself", demo.Display, demo.DisplayIsSummary)
	}

	st.AutoscaleMin, st.AutoscaleMax = 2, 9
	scale := b.EnableAutoscaling(st)
	if !slices.Contains(scale.Argv, "--min-nodes=2") || !slices.Contains(scale.Argv, "--max-nodes=9") {
		t.Errorf("autoscaling argv = %v", scale.Argv)
	}

	filestore := b.DeployFilestoreCSI(st)
	if filestore.Label != "deploy filestore csi driver" {
		t.Errorf("filestore label = %q", filestore.Label)
	}
	if filestore.Argv[0] != "bash" || filestore.Argv[1] != "-c" {
		t.Errorf("filestore argv = %v", filestore.Argv)
	}
	if !strings.Contains(filestore.Argv[2], "GcpFilestoreCsiDriver=DISABLED") {
		t.Errorf("filestore script missing addon disable check: %s", filestore.Argv[2])
	}
	if !slices.Contains(filestore.Env, "PROJECT_ID=acme") {
		t.Errorf("filestore env missing project ID: %v", filestore.Env)
	}

	// Verify is a script now, so it can be pointed at the installed cluster;
	// the display stays the command the user would type.
	verify := b.Verify(st)
	if verify.Argv[0] != "bash" || !strings.HasSuffix(verify.Argv[2], "\nkubectl get pods -n ate-system") || verify.Display != "kubectl get pods -n ate-system" {
		t.Errorf("verify argv = %v, display %q", verify.Argv, verify.Display)
	}
}

// A digest-qualified tag is a valid --image-tag upstream, but only the tag part
// of it is a valid version label, so VERSION must be cut at the "@".
func TestPrebuiltVersionDropsADigestQualifiedTag(t *testing.T) {
	st := prebuiltSetup(t)
	st.ImageTag = "v0.1.0@sha256:" + strings.Repeat("ab", 32)

	env := NewBuilder("/tmp/substrate-pin", true).DeployAteSystem(st).Env
	if want := "VERSION=v0.1.0"; !slices.Contains(env, want) {
		t.Errorf("pre-built env missing %q: %v", want, env)
	}
}

// ate-setup refuses to deploy the control plane without a credential provider,
// so the deploy passes the bundled one unless the caller chose another.
func TestDeployAteSystemCredentialProvider(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)

	t.Setenv("ATE_CREDENTIAL_PROVIDER", "")
	env := b.DeployAteSystem(prebuiltSetup(t)).Env
	if want := `ATE_CREDENTIAL_PROVIDER={"name":"k8s.io"}`; !slices.Contains(env, want) {
		t.Errorf("deploy env missing %q: %v", want, env)
	}

	t.Setenv("ATE_CREDENTIAL_PROVIDER", `{"enabled":false}`)
	for _, e := range b.DeployAteSystem(prebuiltSetup(t)).Env {
		if strings.HasPrefix(e, "ATE_CREDENTIAL_PROVIDER=") {
			t.Errorf("deploy env overrides the caller's ATE_CREDENTIAL_PROVIDER with %q", e)
		}
	}

	// Only atenet-egress calls a provider, and ate-setup refuses one beside
	// the skip, so a run without atenet-egress selects none. The caller's
	// own value still stands.
	skip := prebuiltSetup(t)
	skip.NoAtenetEgress = true
	t.Setenv("ATE_CREDENTIAL_PROVIDER", "")
	env = b.DeployAteSystem(skip).Env
	if want := `ATE_CREDENTIAL_PROVIDER={"enabled":false}`; !slices.Contains(env, want) {
		t.Errorf("deploy env without atenet-egress missing %q: %v", want, env)
	}
	// GatewaySkips lets no other exported provider reach a deploy without
	// atenet-egress.
	t.Setenv("ATE_CREDENTIAL_PROVIDER", `{"enabled": false}`)
	for _, e := range b.DeployAteSystem(skip).Env {
		if strings.HasPrefix(e, "ATE_CREDENTIAL_PROVIDER=") {
			t.Errorf("deploy env without atenet-egress overrides the caller's ATE_CREDENTIAL_PROVIDER with %q", e)
		}
	}
}

// A registry refuses a tag outside the image tag grammar. Catching it at the
// prompt beats finding out once the cluster is half installed.
func TestCheckImageTag(t *testing.T) {
	ok := []string{
		testImageTag,
		"v0.1.0@sha256:" + strings.Repeat("ab", 32), // the digest is not part of the version
		"40ca1ce6",
		"1",
		"release_2026.09.02-rc1",
		"v0.1.0-",
		"_v1",
		strings.Repeat("v", 128),
	}
	for _, tag := range ok {
		if err := CheckImageTag(tag); err != nil {
			t.Errorf("CheckImageTag(%q) = %v, want nil", tag, err)
		}
	}
	bad := []string{
		"",
		"-v0.1.0",                // cannot begin with '-'
		".v1",                    // or '.'
		"my/team:v1",             // a registry path is not a tag
		"v0.1.0 ",                // trailing space
		"héllo",                  // not ASCII alphanumeric
		strings.Repeat("v", 129), // one over the tag limit
	}
	for _, tag := range bad {
		if err := CheckImageTag(tag); err == nil {
			t.Errorf("CheckImageTag(%q) = nil, want an error", tag)
		}
	}
}

// prebuiltSetup is testSetup after the images step chose a published release.
func prebuiltSetup(t *testing.T) *state.Setup {
	t.Helper()
	st := state.NewSetup()
	st.ProjectID = "acme"
	st.ProjectNumber = "42"
	st.ImageRepo, st.ImageTag = testImageRepo, testImageTag
	if err := st.ApplyProjectDefaults(); err != nil {
		t.Fatalf("ApplyProjectDefaults: %v", err)
	}
	return st
}

// A pre-built install builds nothing and pushes nothing, so it must not carry
// a registry to push to. VERSION is left out for a subtler reason: ate-setup
// takes the Substrate version from the image tag, and that tag is what the
// atelet actually is — a checkout's commit stamp would overwrite it with a lie.
func TestPrebuiltEnvDropsTheBuildVariables(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	b.UseSource(Revision{Repo: RepoURL, Commit: Commit})
	env := b.DeployAteSystem(prebuiltSetup(t)).Env

	for _, unwanted := range []string{"KO_DOCKER_REPO", "KO_DEFAULTPLATFORMS"} {
		for _, e := range env {
			if strings.HasPrefix(e, unwanted+"=") {
				t.Errorf("pre-built env must not set %s: %v", unwanted, env)
			}
		}
	}
	// VERSION names the atelet DaemonSet and labels the nodes, so it has to be
	// the tag the images came from — not b.Version, which describes the
	// checkout, and not whatever the caller's shell happens to export.
	if want := "VERSION=" + testImageTag; !slices.Contains(env, want) {
		t.Errorf("pre-built env missing %q: %v", want, env)
	}
	// The rest of the dev-env contract still applies: the checkout is fetched
	// either way, because ate-setup reads the manifests from source.
	for _, want := range []string{"PROJECT_ID=acme", "CLUSTER_NAME=substrate-test", "NO_DEV_ENV=1"} {
		if !slices.Contains(env, want) {
			t.Errorf("pre-built env missing %q: %v", want, env)
		}
	}
}

// The image flags are what actually point ate-setup at the published images,
// and they are persistent flags, so the demo deploy needs them too.
func TestPrebuiltDeployPassesTheImageFlags(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	st := prebuiltSetup(t)

	// A tag is user input, so the script quotes it; Display is prose the user
	// reads, so it does not.
	wantArgv := " --image-repo " + ShellQuote(testImageRepo) + " --image-tag " + ShellQuote(testImageTag)
	wantDisplay := " --image-repo " + testImageRepo + " --image-tag " + testImageTag
	for _, spec := range []execx.Spec{b.DeployAteSystem(st), b.DeployDemo(st, "counter")} {
		if !strings.Contains(spec.Argv[2], wantArgv) {
			t.Errorf("%s argv missing the image flags:\n%s", spec.Label, spec.Argv[2])
		}
		if !strings.Contains(spec.Display, wantDisplay) {
			t.Errorf("%s display missing the image flags: %q", spec.Label, spec.Display)
		}
		if err := exec.Command("bash", "-n", "-c", spec.Argv[2]).Run(); err != nil {
			t.Errorf("%s script is not valid shell: %v", spec.Label, err)
		}
	}
	// A build from source must not pass them; ate-setup would then skip the
	// build it was asked for.
	if strings.Contains(b.DeployAteSystem(testSetup(t)).Argv[2], "--image-repo") {
		t.Error("a source build must not pass --image-repo")
	}
}

// Two revisions must never share a cache directory or a ko version stamp, or
// one build's images get installed as another's.
func TestUseSourceMovesTheManagedTree(t *testing.T) {
	const fork = "https://github.com/annapendleton/substrate.git"
	const sha = "0123456789abcdef0123456789abcdef01234567"

	b := NewBuilder(filepath.Join(t.TempDir(), treePrefix+ShortCommit()), true)
	before := b.Root
	b.UseSource(Revision{Repo: fork, Commit: sha})

	if b.Root == before {
		t.Errorf("Root did not follow the revision: %s", b.Root)
	}
	if !strings.HasSuffix(b.Root, treePrefix+shorten(sha)) {
		t.Errorf("Root = %q, want a tree named for %s", b.Root, shorten(sha))
	}
	if b.Version != "substrate-"+shorten(sha) {
		t.Errorf("Version = %q, want the new commit's stamp", b.Version)
	}
	script := b.Bootstrap(testSetup(t)).Argv[2]
	if !strings.Contains(script, "fetch -q --depth 1 "+ShellQuote(fork)+" "+sha) {
		t.Errorf("fetch does not name the chosen fork and commit:\n%s", script)
	}
	// A URL is user input now, so it reaches bash as one word whatever is in it.
	if err := exec.Command("bash", "-n", "-c", script).Run(); err != nil {
		t.Errorf("fetch script is not valid shell: %v\n%s", err, script)
	}
}

// A checkout the user passed with --substrate-root is theirs: the revision is
// still recorded for the standalone teardown, but nothing moves on disk.
func TestUseSourceLeavesAnExplicitCheckoutInPlace(t *testing.T) {
	root := fakeCheckout(t)
	b := NewBuilder(root, false)
	b.UseSource(Revision{Repo: "https://example.com/substrate.git", Commit: strings.Repeat("a", 40)})

	if b.Root != root {
		t.Errorf("Root = %q, want the user's checkout %q", b.Root, root)
	}
	if b.Version != "substrate-local" {
		t.Errorf("Version = %q, want substrate-local", b.Version)
	}
}

// The upgrade's one command fetches the installed commit and the new one into
// directories that stay, reuses a tree it already fetched whole, and then
// records the new version (best effort: no cluster here, so it only warns).
func TestFetchTreesFetchesBothCommits(t *testing.T) {
	origin := filepath.Join(t.TempDir(), "origin")
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", origin}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(origin, "go.mod"), []byte("module example.com/substrate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "go.mod")
	run("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "old")
	oldSHA := run("rev-parse", "HEAD")
	run("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "new")
	newSHA := run("rev-parse", "HEAD")

	b := NewBuilder(filepath.Join(t.TempDir(), "cache", "substrate-x"), true)
	b.UseSource(Revision{Repo: origin, Commit: newSHA})
	st := testSetup(t)
	st.InstalledCommit, st.InstalledVersion = oldSHA, "substrate-"+shorten(oldSHA)

	// A path with a space and a $ in it: the script must quote it
	// everywhere, messages included, or set -u aborts on the expansion.
	base := filepath.Join(t.TempDir(), "up grades $HOME_x")
	installedDir, nextDir := b.UpgradeTrees(base, st)
	if installedDir == nextDir || !strings.HasPrefix(installedDir, base) {
		t.Fatalf("UpgradeTrees = %q, %q", installedDir, nextDir)
	}
	spec := b.FetchTrees(st, installedDir, nextDir)
	if script := spec.Argv[len(spec.Argv)-1]; strings.Contains(script, "kubectl") || strings.Contains(script, "gcloud") {
		t.Fatalf("FetchTrees must not touch the cluster:\n%s", script)
	}
	// A tree left half-fetched, without its marker, is replaced whole.
	if err := os.MkdirAll(installedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installedDir, "leftover"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		out, err := exec.Command(spec.Argv[0], spec.Argv[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("fetch run %d: %v\n%s", i, err, out)
		}
		if i == 1 && !strings.Contains(string(out), "Using cached") {
			t.Errorf("second run should reuse the trees:\n%s", out)
		}
		if !strings.Contains(string(out), " "+installedDir) {
			t.Errorf("run %d should print the tree's path as it is:\n%s", i, out)
		}
	}
	for dir, want := range map[string]string{installedDir: oldSHA, nextDir: newSHA} {
		got, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%s is at %q (%v), want %s", dir, strings.TrimSpace(string(got)), err, want)
		}
		// The marker must not count as a change: Go would stamp a binary
		// built here as dirty.
		if status, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); err != nil || len(status) != 0 {
			t.Errorf("%s is not clean after the fetch (%v):\n%s", dir, err, status)
		}
	}
	if _, err := os.Stat(filepath.Join(installedDir, "leftover")); err == nil {
		t.Errorf("a marker-less tree should have been replaced, not fetched into")
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), stageInfix) {
			t.Errorf("staging directory left behind: %s", e.Name())
		}
	}
	// The installed commit was read off the cluster, not resolved against
	// the repository; one it cannot serve has to say so, not die in git.
	st.InstalledCommit = "0123456789abcdef0123456789abcdef01234567"
	missingDir, _ := b.UpgradeTrees(base, st)
	missing := b.FetchTrees(st, missingDir, nextDir)
	if out, err := exec.Command(missing.Argv[0], missing.Argv[1:]...).CombinedOutput(); err == nil || !strings.Contains(string(out), "is not in "+origin) {
		t.Errorf("a commit the repository cannot serve should be reported (%v):\n%s", err, out)
	}
	if _, err := os.Stat(missingDir); err == nil {
		t.Errorf("a failed fetch should leave no tree at %s", missingDir)
	}
	// Setting up ~/ate-upgrade lays it out the way the runbook's own block
	// does, from the trees just fetched and the cluster's record.
	home, records := t.TempDir(), t.TempDir()
	t.Setenv("ATE_RECORD_DIR", records)
	record, err := RecordPath(st)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(records, "installs", "gke_acme_"+st.Zone+"_"+st.ClusterName+".yaml"); record != want {
		t.Fatalf("RecordPath = %q, want %q", record, want)
	}
	prepare := b.PrepareUpgrade(st, installedDir, nextDir)
	if out, err := runPrepare(t, prepare, home); err == nil || !strings.Contains(out, "no ate-setup record") || !strings.Contains(out, record) {
		t.Errorf("a missing record should stop the set-up (%v):\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(home, "ate-upgrade")); err == nil {
		t.Errorf("a set-up without a record should leave no ~/ate-upgrade")
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	// A record that names no bucket cannot grant the transfer account on one.
	if err := os.WriteFile(record, []byte("cluster:\n  substrateVersion: "+st.InstalledVersion+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runPrepare(t, prepare, home); err == nil || !strings.Contains(out, "names no snapshot bucket") {
		t.Errorf("a record without a bucket should stop the set-up (%v):\n%s", err, out)
	}
	if err := os.WriteFile(record, []byte("cluster:\n  substrateVersion: "+st.InstalledVersion+"\nstorage:\n  bucketName: ate-snapshots-acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// It creates the service account for the bucket the record names, which
	// the upgrade track never asks for, and installs the installed release's
	// kubectl-ate.
	if out, err := runPrepare(t, prepare, home); err != nil {
		t.Fatalf("set-up: %v\n%s", err, out)
	}
	if got, _ := os.Readlink(filepath.Join(home, "ate-upgrade", "old")); got != installedDir {
		t.Errorf("~/ate-upgrade/old links to %q, want %q", got, installedDir)
	}
	if got, _ := os.Readlink(filepath.Join(home, "ate-upgrade", "new")); got != nextDir {
		t.Errorf("~/ate-upgrade/new links to %q, want %q", got, nextDir)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "ate-upgrade", "old.yaml")); !strings.Contains(string(got), "bucketName: ate-snapshots-acme") {
		t.Errorf("old.yaml is not the record:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "go-args")); !strings.Contains(string(got), "-C\n"+installedDir+"\ninstall\n./cmd/kubectl-ate") || !strings.HasSuffix(string(got), "--bucket\nate-snapshots-acme\n") {
		t.Errorf("go ran with:\n%s", got)
	}
	// A second set-up must not replace the first: it may hold what that
	// upgrade's rollback needs.
	if out, err := runPrepare(t, prepare, home); err == nil || !strings.Contains(out, "left from an earlier upgrade") {
		t.Errorf("a second set-up should refuse (%v):\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, "ate-upgrade", "old.yaml")); err != nil {
		t.Errorf("the refused set-up touched the first one: %v", err)
	}
	// The hand-over line moves a shell to the new tree with the version a
	// build from source needs.
	line := b.UpgradeShellLine(st)
	out, err := exec.Command("bash", "-c", "export HOME="+ShellQuote(home)+"\n"+line+"\nprintf '%s|%s' \"$PWD\" \"$VERSION\"").Output()
	if want := filepath.Join(home, "ate-upgrade", "new") + "|" + b.SubstrateVersion(st); err != nil || string(out) != want {
		t.Errorf("the hand-over line gave %q, %v; want %q", out, err, want)
	}
	if notes := strings.Join(b.UpgradeNotes(st), "\n"); !strings.Contains(notes, "export VERSION="+st.InstalledVersion+" there") {
		t.Errorf("a build from source needs the rollback version:\n%s", notes)
	}
	if summary := b.UpgradeSummary(st); !strings.Contains(summary, b.RunbookURL()) || !strings.Contains(summary, line) {
		t.Errorf("UpgradeSummary lacks the runbook or the line:\n%s", summary)
	}
}

// The runbook link names the new commit, not main: the runbook runs from that
// tree, and main's can describe steps the new release does not have.
func TestRunbookURLNamesTheNewCommit(t *testing.T) {
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	if got, want := b.RunbookURL(), "https://github.com/agent-substrate/substrate/blob/"+Commit+"/docs/guides/upgrade.md"; got != want {
		t.Errorf("RunbookURL() = %s, want %s", got, want)
	}
}

// runPrepare runs PrepareUpgrade's script with home as HOME, and with gcloud
// and go stubbed: gcloud writes the kubeconfig it was pointed at, as
// get-credentials would, and go records its arguments in ~/go-args.
func runPrepare(t *testing.T, spec execx.Spec, home string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range map[string]string{
		"gcloud": "#!/bin/sh\nif [ -n \"${KUBECONFIG:-}\" ]; then : > \"$KUBECONFIG\"; fi\n",
		"go":     "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$HOME/go-args\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Pre-built images take their version from the tag in the record, so the
// set-up moves new.yaml to the new registry and tag, and the hand-over sets
// the release the runbook builds worker images from and clears any VERSION
// that would override the tag; a rollback needs nothing from the shell.
//
// The set-up also fetches the cluster's credentials into ~/ate-upgrade, and
// the hand-over points the shell's kubectl and ate-setup at that file: the
// runbook's own block would `kubectl config use-context` instead, moving
// the user's current context for the whole upgrade.
func TestUpgradeSummaryForPrebuiltImages(t *testing.T) {
	records, home, old, next := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("ATE_RECORD_DIR", records)
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	st := testSetup(t)
	st.ImageRepo, st.ImageTag = testImageRepo, "v0.6.1@sha256:5249637d3f23159045f6143efd01829d059a9f34a171c15b2464db213e501a42"
	st.InstalledVersion = "v0.6.0"
	record, err := RecordPath(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("images:\n  repo: registry.example.com/old\n  tag: v0.6.0\nstorage:\n  bucketName: ate-snapshots-acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prepare := b.PrepareUpgrade(st, old, next)
	if script := prepare.Argv[len(prepare.Argv)-1]; !strings.Contains(script, `KUBECONFIG="$stage/kubeconfig" gcloud container clusters get-credentials `+ShellQuote(st.ClusterName)) {
		t.Errorf("set-up fetches credentials somewhere other than the staged ~/ate-upgrade:\n%s", script)
	}
	if out, err := runPrepare(t, prepare, home); err != nil {
		t.Fatalf("set-up: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "ate-upgrade", "new.yaml")); !strings.Contains(string(got), "  repo: "+testImageRepo+"\n  tag: v0.6.1\n") {
		t.Errorf("new.yaml should name the new registry and tag:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "ate-upgrade", "old.yaml")); !strings.Contains(string(got), "  repo: registry.example.com/old\n  tag: v0.6.0\n") {
		t.Errorf("old.yaml should stay the record:\n%s", got)
	}
	kubeconfig := filepath.Join(home, "ate-upgrade", "kubeconfig")
	if _, err := os.Stat(kubeconfig); err != nil {
		t.Errorf("the credentials should land in ~/ate-upgrade with the rest: %v", err)
	}
	line := b.UpgradeShellLine(st)
	if line != "cd ~/ate-upgrade/new && export KUBECONFIG=~/ate-upgrade/kubeconfig && export NEW_RELEASE=v0.6.1 && unset VERSION" {
		t.Errorf("pre-built hand-over line: %s", line)
	}
	// Pasted into a shell, the line has to resolve ~ in the export too.
	paste := exec.Command("bash", "-c", line+"\nprintf '%s' \"$KUBECONFIG\"")
	paste.Env = append(os.Environ(), "HOME="+home)
	out, err := paste.Output()
	if err != nil || string(out) != kubeconfig {
		t.Errorf("the hand-over line points kubectl at %q, %v; want %q", out, err, kubeconfig)
	}
	if summary := b.UpgradeSummary(st); strings.Contains(summary, "export VERSION") {
		t.Errorf("a pre-built hand-over should not export a version:\n%s", summary)
	}
}

// RecordImageRepo reads the registry under images and nothing else: a repo
// key under another section is not it, and a build from source has none.
func TestRecordImageRepo(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		record string
		want   string
	}{
		"pre-built":  {"cluster:\n  substrateVersion: v0.5.0\nimages:\n  repo: us-docker.pkg.dev/acme/mirror\n  tag: v0.5.0\n", "us-docker.pkg.dev/acme/mirror"},
		"source":     {"ko:\n  dockerRepo: us-west1-docker.pkg.dev/acme/ate-images\n", ""},
		"other repo": {"git:\n  repo: https://example.com/x.git\nimages:\n  tag: v0.5.0\n", ""},
		"empty repo": {"images:\n  repo: \n", ""},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".yaml")
		if err := os.WriteFile(path, []byte(tc.record), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := RecordImageRepo(path); !ok || got != tc.want {
			t.Errorf("%s: RecordImageRepo = %q/%v, want %q/true", name, got, ok, tc.want)
		}
	}
	if _, ok := RecordImageRepo(filepath.Join(dir, "missing.yaml")); ok {
		t.Error("a missing record should report ok = false")
	}
}

// The runbook copies the record and changes only its tag, so the new
// version has to come from the kind of images the record installs.
func TestCheckImageSourceReadsTheRecord(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	st := testSetup(t)
	if err := CheckImageSource(st); err != nil {
		t.Errorf("without a record there is nothing to check, got %v", err)
	}
	record, err := RecordPath(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(record, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const prebuilt = "cluster:\n  substrateVersion: v0.6.0\nimages:\n  repo: registry.example.com/substrate\n  tag: v0.6.0\nko:\n  defaultPlatforms: linux/amd64\n"
	const source = "cluster:\n  substrateVersion: substrate-0123456789ab\nko:\n  dockerRepo: us-west1-docker.pkg.dev/acme/ate-images\n"
	for _, tc := range []struct {
		record       string
		nextPrebuilt bool
		ok           bool
	}{
		{prebuilt, true, true},
		{prebuilt, false, false},
		{source, false, true},
		{source, true, false},
	} {
		write(tc.record)
		st.ImageRepo, st.ImageTag = "", ""
		if tc.nextPrebuilt {
			st.ImageRepo, st.ImageTag = testImageRepo, "v0.6.1"
		}
		if err := CheckImageSource(st); (err == nil) != tc.ok {
			t.Errorf("record %q, next pre-built=%v: %v, want ok=%v", tc.record, tc.nextPrebuilt, err, tc.ok)
		}
	}
}

// The runbook's table: patch releases of one minor, and from 1.0 the next
// minor. Versions that are not releases are only compared for equality.
func TestCheckUpgrade(t *testing.T) {
	for _, tc := range []struct {
		installed, next string
		ok              bool
	}{
		{"v0.6.0", "v0.6.1", true},
		{"v0.6.1", "v0.6.5", true},
		{"v1.0.0-rc.1", "v1.0.0-rc.2", true},
		{"v1.0.0-rc.2", "v1.0.0", true},
		// Every earlier pin of this installer moves to the v1.0.0 pin: a
		// pre-release sorts before its release.
		{"v1.0.0-rc.1", "v1.0.0", true},
		{"v1.0.0-rc.3", "v1.0.0", true},
		{"v1.0.0-rc.9", "v1.0.0-rc.10", true},
		// Moving from 1.0.x onto the 1.1 release candidate and final release.
		{"v1.0.0", "v1.1.0-rc.1", true},
		{"v1.0.1", "v1.1.0-rc.1", true},
		{"v1.1.0-rc.1", "v1.1.0", true},
		{"v1.0.0", "v1.1.0", true},
		{"v1.0.3", "v1.1.0", true},
		// v1.1+ ate-setup enforces upgradepolicy (>= v1.0.0 source, and both
		// source and target must be vX.Y.Z or vX.Y.Z-rc.N tags).
		{"v1.1.0-rc.1", "v1.1.0-rc.2", true},
		{"v1.0.0-rc.1", "v1.1.0-rc.1", false},
		{"v1.0.0-rc.3", "v1.1.0-rc.1", false},
		{"v1.0.0-rc.3", "v1.1.0", false},
		{"v0.6.0", "v1.1.0-rc.1", false},
		{"substrate-0123456789", "v1.1.0-rc.1", false},
		{"substrate-0123456789", "v1.1.0", false},
		{"v1.0.0", "v1.1.0-gke.1", false},
		{"v1.0.0-gke.1", "v1.1.0-rc.1", false},
		{"v1.0.0", "v1.1.0-alpha.1", false},
		{"substrate-0123456789", "substrate-abcdef0123", true},
		{"substrate-0123456789", "v0.6.1", true},
		{"v0.6.0", "v0.6.0", false},
		{"substrate-0123456789", "substrate-0123456789", false},
		{"v0.5.2", "v0.6.0", false},
		{"v1.0.0", "v1.2.0", false},
		{"v1.0.0", "v1.2.0-rc.1", false},
		{"v1.4.0", "v2.0.0", false},
		{"v0.6.1", "v0.6.0", false},
		{"v1.1.0", "v1.0.5", false},
		{"v1.1.0-rc.1", "v1.0.0", false},
		{"v1.1.0", "v1.1.0-rc.1", false},
		{"v1.1.0-rc.1", "v1.1.0-rc.1", false},
		{"v1.2.3", "v1.2.3-rc.1", false},
		{"v1.0.0-rc.10", "v1.0.0-rc.9", false},
	} {
		if err := CheckUpgrade(tc.installed, tc.next); (err == nil) != tc.ok {
			t.Errorf("CheckUpgrade(%s, %s) = %v, want ok=%v", tc.installed, tc.next, err, tc.ok)
		}
	}

	// Pre-built v1.1+ trees enforce upstream upgradepolicy even when the
	// target image tag is non-release (e.g. "latest" or missing "v" prefix).
	for _, tc := range []struct {
		installed, next string
		enforceV11      bool
		ok              bool
	}{
		{"v1.0.0", "1.1.0-rc.1", true, false},
		{"v1.0.0", "latest", true, false},
		{"v1.0.0", "v1.1.0-rc.1", true, true},
		{"v1.0.0-rc.1", "v1.0.1", true, false},
		{"v1.0.0", "latest", false, true},
	} {
		if err := CheckUpgradeForTarget(tc.installed, tc.next, tc.enforceV11); (err == nil) != tc.ok {
			t.Errorf("CheckUpgradeForTarget(%s, %s, %v) = %v, want ok=%v", tc.installed, tc.next, tc.enforceV11, err, tc.ok)
		}
	}
}

// Only a build from source of a tree with the envoy-dataplane image runs
// docker. Asking anyone else for docker would block
// installs that never touch it.
func TestBuildsWithDockerOnlyForAnEnvoyBuildFromSource(t *testing.T) {
	t.Setenv("ATE_ATENET_DATAPLANE", "")
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	st := testSetup(t)
	if b.BuildsWithDocker(st) {
		t.Error("the pin predates envoy-dataplane, so it must not need docker")
	}
	b.UseSource(Revision{Repo: RepoURL, Commit: strings.Repeat("a", 40), EnvoyDataplane: true})
	if !b.BuildsWithDocker(st) {
		t.Error("a source build of a tree with envoy-dataplane must need docker")
	}
	st.ImageRepo, st.ImageTag = testImageRepo, "v0.2.0"
	if b.BuildsWithDocker(st) {
		t.Error("a pre-built install must not need docker")
	}
}

// --substrate-root is built as it stands, so the tree on disk decides, not the
// revision the images step recorded.
func TestBuildsWithDockerReadsAUserSuppliedTree(t *testing.T) {
	t.Setenv("ATE_ATENET_DATAPLANE", "")
	root := fakeCheckout(t)
	b := NewBuilder(root, false)
	b.UseSource(Revision{Repo: RepoURL, Commit: strings.Repeat("a", 40), EnvoyDataplane: true})
	st := testSetup(t)
	if b.BuildsWithDocker(st) {
		t.Error("a tree without the Dockerfile must not need docker")
	}
	path := filepath.Join(root, EnvoyDockerfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !b.BuildsWithDocker(st) {
		t.Error("a tree with the Dockerfile must need docker")
	}
}

func TestArtifactRegistryBootstrap(t *testing.T) {
	for _, tc := range []struct {
		name, override, registry  string
		managed, prebuilt, create bool
	}{
		{"default source registry", "", "europe-west4-docker.pkg.dev/acme/build-images", true, false, true},
		{"custom source registry", "registry.example.com/shared", "registry.example.com/shared", true, false, false},
		{"prebuilt images", "", "", true, true, false},
		{"local source checkout", "", "europe-west4-docker.pkg.dev/acme/build-images", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREATE_ARTIFACT_REPOSITORY", fmt.Sprint(!tc.create))
			st := testSetup(t)
			st.Zone, st.ArtifactRegistryRepository = "europe-west4-a", "build-images"
			st.KoDockerRepo = tc.override
			if tc.prebuilt {
				st.ImageRepo, st.ImageTag = testImageRepo, testImageTag
			}
			b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), tc.managed)
			b.SetupGCP = "/src/substrate-gke/tools/setup-gcp"
			b.UseSource(Revision{Repo: RepoURL, Commit: strings.Repeat("a", 40)})
			spec := b.Bootstrap(st)
			for _, want := range []string{"CREATE_ARTIFACT_REPOSITORY=" + fmt.Sprint(tc.create), "ARTIFACT_REGISTRY_REPOSITORY=build-images", "GCE_REGION=europe-west4"} {
				if !slices.Contains(spec.Env, want) {
					t.Errorf("missing %q in %v", want, spec.Env)
				}
			}
			if !tc.prebuilt && !slices.Contains(spec.Env, "KO_DOCKER_REPO="+tc.registry) {
				t.Errorf("build must use %q", tc.registry)
			}
			// Bootstrap needs the pre-built registry to grant or print the
			// nodes' image pull access; a build names it in KO_DOCKER_REPO.
			if slices.Contains(spec.Env, "ATE_IMAGE_REPO="+st.ImageRepo) != tc.prebuilt {
				t.Errorf("ATE_IMAGE_REPO must be passed for pre-built images only: %v", spec.Env)
			}
			steps := 9
			if tc.create {
				steps++
			}
			if slices.Contains(spec.SimLines, "Step 2/10: Creating Artifact Registry repository...") != tc.create || !slices.Contains(spec.SimLines, fmt.Sprintf("Step %d/%d: Creating Monitoring Dashboards...", steps, steps)) {
				t.Errorf("unexpected bootstrap output: %v", spec.SimLines)
			}
			if slices.Contains(spec.SimLines, ArtifactRepositoryCreatedLine) {
				t.Errorf("dry-run bootstrap sim lines must stay conservative and omit created marker: %v", spec.SimLines)
			}
			if tc.create {
				st.MarkArtifactRepositoryCreated()
			}
			if strings.Contains(b.CleanupCommand(st, CleanupComplete), "--delete-repository") != tc.create {
				t.Errorf("cleanup does not match repository creation: %s", b.CleanupCommand(st, CleanupComplete))
			}
		})
	}
}

func TestCleanupCommandRepositoryOptions(t *testing.T) {
	b := NewBuilder(t.TempDir(), true)
	for _, tc := range []struct {
		name, repository, registry, imageRepo string
		created                               bool
		suffix                                string
	}{
		{"default repository created", "", "", "", true, " --delete-repository"},
		{"default repository existing", "", "", "", false, ""},
		{"explicit default created", "ate-images", "", "", true, " --delete-repository"},
		{"explicit default existing", "ate-images", "", "", false, ""},
		{"custom repository created", "build-images", "", "", true, " --repository 'build-images' --delete-repository"},
		{"custom repository existing", "build-images", "", "", false, ""},
		{"custom registry", "build-images", "registry.example.com/shared", "", true, ""},
		{"prebuilt images", "build-images", "", testImageRepo, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testSetup(t)
			st.Zone = "europe-west4-a"
			st.ArtifactRegistryRepository, st.KoDockerRepo, st.ImageRepo = tc.repository, tc.registry, tc.imageRepo
			if tc.created {
				st.MarkArtifactRepositoryCreated()
			}
			base := CleanupCommand(st.ProjectID, st.ClusterName, st.Zone, st.BucketName, CleanupComplete)
			if got, want := b.CleanupCommand(st, CleanupComplete), base+tc.suffix; got != want {
				t.Errorf("cleanup = %q, want %q", got, want)
			}
			// The scoped forms keep the repository options: the
			// repository is this install's own, whoever made the cluster.
			if got, want := b.CleanupCommand(st, CleanupClusterScoped), base+" --cluster-scoped"+tc.suffix; got != want {
				t.Errorf("cluster-scoped cleanup = %q, want %q", got, want)
			}
			if got, want := b.CleanupCommand(st, CleanupKeepCluster), base+" --keep-cluster"+tc.suffix; got != want {
				t.Errorf("keep-cluster cleanup = %q, want %q", got, want)
			}
		})
	}
}

// Guard the cross-module log contract between tools/setup-gcp and installer (#166).
func TestArtifactRepositoryLogMarkersMatchSetupGCP(t *testing.T) {
	path := filepath.Join("..", "..", "..", "tools", "setup-gcp", "cmd", "repository.go")
	src, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		t.Skip("sibling tools/setup-gcp checkout not present")
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, marker := range []string{
		ArtifactRepositoryCreateAttemptLine,
		ArtifactRepositoryCreateAcceptedLine,
		ArtifactRepositoryCreateFailedLine,
		ArtifactRepositoryCreatedLine,
		ArtifactRepositoryExistingLine,
	} {
		want := `slog.Info("` + marker + `"`
		if !strings.Contains(string(src), want) {
			t.Errorf("%s does not contain %s", path, want)
		}
	}
}

// The fetch row names the revision the run uses: the pin, a commit the images
// step chose instead, or a tree the user supplied, which is not fetched.
func TestFetchLabelNamesTheRevision(t *testing.T) {
	pinned := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	if got, want := pinned.FetchLabel(), "Fetch the pinned substrate checkout ("+ShortCommit()+")"; got != want {
		t.Errorf("pinned: %q, want %q", got, want)
	}
	selected := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	selected.UseSource(Revision{Repo: RepoURL, Commit: strings.Repeat("b", 40)})
	if got, want := selected.FetchLabel(), "Fetch the selected substrate checkout (bbbbbbbbbbbb)"; got != want {
		t.Errorf("selected commit: %q, want %q", got, want)
	}
	fork := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	fork.UseSource(Revision{Repo: "https://github.com/someone/substrate.git", Commit: Commit})
	if got := fork.FetchLabel(); !strings.HasPrefix(got, "Fetch the selected substrate checkout") {
		t.Errorf("the pinned commit from another repository: %q, want the selected label", got)
	}
	root := t.TempDir()
	local := NewBuilder(root, false)
	if got, want := local.FetchLabel(), "Use the substrate checkout at "+root; got != want {
		t.Errorf("local tree: %q, want %q", got, want)
	}
}

// Client IDs are entered comma-separated: trimmed, empty entries and
// duplicates dropped, each a spiffe:// URI with a trust domain, and at least
// one, since ate-setup refuses an empty allowlist.
func TestParseSPIFFEIDs(t *testing.T) {
	const frontend = "spiffe://cluster.local/ns/shop/sa/frontend"
	const jobs = "spiffe://cluster.local/ns/shop/sa/jobs"
	ids, err := ParseSPIFFEIDs(" " + frontend + ", ," + jobs + "," + frontend)
	if err != nil || !slices.Equal(ids, []string{frontend, jobs}) {
		t.Errorf("ParseSPIFFEIDs = %v, %v; want %v", ids, err, []string{frontend, jobs})
	}
	for _, bad := range []string{"", " , ", "cluster.local/ns/shop/sa/frontend", "https://cluster.local/ns/a/sa/b", "spiffe:///ns/a/sa/b", "spiffe://cluster.local/ns/a/sa/b?x=1"} {
		if _, err := ParseSPIFFEIDs(bad); err == nil {
			t.Errorf("ParseSPIFFEIDs(%q) accepted it", bad)
		}
	}
}

// The control-plane deploy passes exactly the allowlist the IngressClients
// step set, whatever the caller exported: no merge.
func TestDeployCarriesTheEnteredIngressAllowlist(t *testing.T) {
	const frontend = "spiffe://cluster.local/ns/shop/sa/frontend"
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", "spiffe://cluster.local/ns/old/sa/default")
	st := testSetup(t)
	st.IngressAllowedSPIFFEIDs = []string{frontend}
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	env := b.DeployAteSystem(st).Env
	if !slices.Contains(env, "ATE_INGRESS_ALLOWED_SPIFFE_IDS="+frontend) {
		t.Errorf("deploy env lacks the entered allowlist: %v", env)
	}
}

// The Envoy router admits only allowlisted clients, so the tour cannot curl an
// actor from the user's machine; a tree with the counter driver runs such a
// client.
func TestNextStepsFollowTheRouter(t *testing.T) {
	st := testSetup(t)
	root := fakeCheckout(t)
	b := NewBuilder(root, false)

	// The lead points the shell at the cluster: the install left the user's
	// kubeconfig alone, so the kubectl commands after it need it.
	lead, demo := b.NextSteps(st)
	joined := strings.Join(demo, "\n")
	if lead != KubeconfigExport(st) || strings.Contains(joined, "curl ") || !strings.Contains(joined, "kubectl ate create actor my-counter-1 -a ate-demo-counter --template counter") {
		t.Errorf("Envoy without a driver: lead %q, demo %v", lead, demo)
	}
	if note := b.RouterNote(st); !strings.Contains(note, "allowlist") || !strings.Contains(note, b.RouterAuthURL()) {
		t.Errorf("Envoy router note = %q", note)
	}

	if err := os.MkdirAll(filepath.Join(root, CounterDriverDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if lead, demo = b.NextSteps(st); lead != KubeconfigExport(st) || !slices.Equal(demo, []string{"kubectl logs -n ate-demo-counter -l app=counter-driver -f"}) {
		t.Errorf("Envoy with the driver: lead %q, demo %v", lead, demo)
	}
	st.SandboxClass, st.MicroVMDeployed = state.SandboxMicroVM, true
	if _, demo = b.NextSteps(st); !slices.Equal(demo, []string{"kubectl logs -n ate-demo-counter-microvm -l app=counter-driver -f"}) {
		t.Errorf("micro-VM with the driver: demo %v", demo)
	}
}

// From v0.6.0 ate-setup needs a cluster-wide snapshot location. The install's
// own bucket is the one setup-gcp grants access to, so the deploy names its
// root.
func TestDeployCarriesTheSnapshotLocation(t *testing.T) {
	st := testSetup(t)
	st.BucketName = "ate-snapshots-acme-c-z"
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	if env := b.DeployAteSystem(st).Env; !slices.Contains(env, "SNAPSHOT_LOCATION=gs://ate-snapshots-acme-c-z/") {
		t.Errorf("deploy env lacks the snapshot location: %v", env)
	}
}

// The control-plane deploy names the envoy dataplane, whatever the caller
// exported.
func TestDeployNamesTheEnvoyDataplane(t *testing.T) {
	t.Setenv("ATE_ATENET_DATAPLANE", "agentgateway")
	st := testSetup(t)
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	if env := b.DeployAteSystem(st).Env; !slices.Contains(env, "ATE_ATENET_DATAPLANE=envoy") {
		t.Errorf("deploy env lacks ATE_ATENET_DATAPLANE=envoy: %v", env)
	}
}

// Every control-plane deploy names both gateway skips as the run holds them,
// whatever the caller exported.
func TestDeployCarriesTheGatewaySkips(t *testing.T) {
	t.Setenv(NoAtenetRouterEnv, "1")
	t.Setenv(NoAtenetEgressEnv, "")
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", "spiffe://cluster.local/ns/old/sa/default")
	b := NewBuilder(fakeCheckout(t), false)
	for _, tc := range []struct {
		name           string
		router, egress bool
	}{
		{"neither", false, false},
		{"router", true, false},
		{"egress", false, true},
		{"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testSetup(t)
			st.NoAtenetRouter, st.NoAtenetEgress = tc.router, tc.egress
			for _, spec := range []execx.Spec{b.DeployAteSystem(st), b.InstallMicroVMDeps(st)} {
				for _, want := range []string{
					NoAtenetRouterEnv + "=" + strconv.FormatBool(tc.router),
					NoAtenetEgressEnv + "=" + strconv.FormatBool(tc.egress),
					// Sent empty, so an exported allowlist does not reach ate-setup.
					"ATE_INGRESS_ALLOWED_SPIFFE_IDS=",
				} {
					// Only once: of two entries for one variable, the later wins.
					name, _, _ := strings.Cut(want, "=")
					got := slices.DeleteFunc(slices.Clone(spec.Env), func(kv string) bool { return !strings.HasPrefix(kv, name+"=") })
					if !slices.Equal(got, []string{want}) {
						t.Errorf("%s: env has %q, want only %q", spec.Label, got, want)
					}
				}
			}
		})
	}
}

// The gateway skips are read into the setup the way ate-setup reads a bool
// setting. A skip the run cannot honour is refused: a demo without the
// router, and an egress skip beside an exported provider.
func TestGatewaySkips(t *testing.T) {
	for _, tc := range []struct {
		name string
		// router and egress are the exported values.
		router, egress         string
		provider               string // the exported ATE_CREDENTIAL_PROVIDER
		demo                   bool
		wantRouter, wantEgress bool
		wantErr                string
	}{
		{name: "unset"},
		{name: "true and 1", router: "true", egress: "1", wantRouter: true, wantEgress: true},
		{name: "false and 0", router: "false", egress: "0"},
		{name: "a word", router: "yes", wantErr: NoAtenetRouterEnv + ` must be true or false, got "yes"`},
		{name: "upper case", egress: "TRUE", wantErr: NoAtenetEgressEnv + ` must be true or false, got "TRUE"`},
		{name: "demo without the router", router: "true", demo: true, wantErr: "--demo needs atenet-router"},
		{name: "demo without egress", egress: "true", demo: true, wantEgress: true},
		{name: "egress skip with a provider", egress: "true", provider: `{"name":"k8s.io"}`, wantErr: "ate-setup refuses the exported ATE_CREDENTIAL_PROVIDER"},
		{name: "egress skip with no provider selected", egress: "true", provider: `{"enabled": false}`, wantEgress: true},
		{name: "router skip with a provider", router: "true", provider: `{"name":"k8s.io"}`, wantRouter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(NoAtenetRouterEnv, tc.router)
			t.Setenv(NoAtenetEgressEnv, tc.egress)
			t.Setenv("ATE_CREDENTIAL_PROVIDER", tc.provider)
			st := state.NewSetup()
			st.DemoMode = tc.demo
			err := GatewaySkips(st)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("GatewaySkips = %v, want an error with %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || st.NoAtenetRouter != tc.wantRouter || st.NoAtenetEgress != tc.wantEgress {
				t.Errorf("GatewaySkips = %v, and the setup skips router %v, egress %v; want nil, %v, %v", err, st.NoAtenetRouter, st.NoAtenetEgress, tc.wantRouter, tc.wantEgress)
			}
		})
	}
}

// A tree whose ate-setup does not name a gateway skip ignores the variable
// and installs the gateway. The bootstrap and the deploy check the tree on
// disk first, for each skip the run sets.
func TestTreeKnowsTheGatewaySkips(t *testing.T) {
	const (
		setting = "cmd/ate-setup/internal/config/setting.go"
		router  = `Env: "` + NoAtenetRouterEnv + `",` + "\n"
		egress  = `Env: "` + NoAtenetEgressEnv + `",` + "\n"
	)
	// tree is a Substrate checkout that holds files.
	tree := func(files map[string]string) string {
		t.Helper()
		root := fakeCheckout(t)
		for path, content := range files {
			full := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	knowsBoth := tree(map[string]string{setting: router + egress})
	knowsRouter := tree(map[string]string{setting: router})
	noATESetup := tree(nil)

	for _, tc := range []struct {
		name string
		root string
		// router and egress are the skips of the run.
		router, egress bool
		wantErr        string
	}{
		{name: "no skip", root: noATESetup},
		{name: "knows both", root: knowsBoth, router: true, egress: true},
		{name: "knows the one that is set", root: knowsRouter, router: true},
		{name: "knows one of two", root: knowsRouter, router: true, egress: true, wantErr: "predates ate-setup's " + NoAtenetEgressEnv},
		{name: "no ate-setup", root: noATESetup, egress: true, wantErr: "predates ate-setup's " + NoAtenetEgressEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testSetup(t)
			st.NoAtenetRouter, st.NoAtenetEgress = tc.router, tc.egress
			check := treeKnowsSkips(st)
			b := NewBuilder(tc.root, false)
			for _, spec := range []execx.Spec{b.Bootstrap(st), b.DeployAteSystem(st)} {
				if script := spec.Argv[len(spec.Argv)-1]; !strings.Contains(script, "cd "+ShellQuote(tc.root)+"\n"+check) {
					t.Errorf("%s does not check the tree before it runs:\n%s", spec.Label, script)
				}
			}
			cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+check)
			cmd.Dir = tc.root
			out, err := cmd.CombinedOutput()
			if tc.wantErr == "" && err != nil {
				t.Errorf("the check failed: %v\n%s", err, out)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(string(out), tc.wantErr)) {
				t.Errorf("the check = %v, %q; want an error with %q", err, out, tc.wantErr)
			}
		})
	}
}

// Deploy pins the system components only when the cluster has both system
// pools, and never inherits the caller's choice.
func TestDeployAteSystemCordonsOnlyWithSystemPools(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	st := prebuiltSetup(t)
	script := strings.Join(b.DeployAteSystem(st).Argv, " ")
	for _, want := range []string{
		"export ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS=false",
		"kubectl get nodes -l ate.dev/workloadType=ate-system-infra",
		"kubectl get nodes -l ate.dev/workloadType=ate-postgres",
		"export ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS=true",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("deploy script lacks %q:\n%s", want, script)
		}
	}
	if !slices.Contains(b.Bootstrap(st).Env, "SEPARATE_SYSTEM_NODES=true") {
		t.Errorf("bootstrap env lacks SEPARATE_SYSTEM_NODES=true")
	}

	st.SharedSystemNodes = true
	script = strings.Join(b.DeployAteSystem(st).Argv, " ")
	if !strings.Contains(script, "export ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS=false") || strings.Contains(script, "CORDON_SYSTEM_INFRA_COMPONENTS=true") || strings.Contains(script, "kubectl get nodes") {
		t.Errorf("shared system nodes must deploy uncordoned without checking:\n%s", script)
	}
	if !slices.Contains(b.Bootstrap(st).Env, "SEPARATE_SYSTEM_NODES=false") {
		t.Errorf("bootstrap env lacks SEPARATE_SYSTEM_NODES=false")
	}
}

// The check runs as its own script: with the pools present it succeeds, and
// with either missing it fails, against a fake kubectl and gcloud.
func TestCordonCheckScript(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nodes      map[string]string
		kubectlErr bool
		// env selects an external database, which needs no ate-postgres pool.
		env  string
		want string
	}{
		{"both pools", map[string]string{"ate-system-infra": "node/a", "ate-postgres": "node/b"}, false, "", SeparateSystemNodesLine},
		{"no postgres pool", map[string]string{"ate-system-infra": "node/a"}, false, "", SharedSystemNodesLine},
		{"no pools", nil, false, "", SharedSystemNodesLine},
		{"external DSN, no postgres pool", map[string]string{"ate-system-infra": "node/a"}, false, "ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING=postgres://db", SeparateSystemNodesLine},
		{"Cloud SQL, no postgres pool", map[string]string{"ate-system-infra": "node/a"}, false, "ATE_API_POSTGRES_CLOUDSQL_INSTANCE=p:r:i", SeparateSystemNodesLine},
		{"external DSN, no system pool", map[string]string{"ate-postgres": "node/b"}, false, "ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING=postgres://db", SharedSystemNodesLine},
		// A failed check must stop the deploy, not read as "no pools".
		{"kubectl fails", map[string]string{"ate-system-infra": "node/a", "ate-postgres": "node/b"}, true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			write := func(name, body string) {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The check inherits the step's KUBECONFIG; it has no
			// credentials of its own to fetch.
			write("gcloud", "echo \"unexpected gcloud $*\" >&2; exit 1\n")
			kubectl := "case \"$*\" in\n"
			for label, out := range tc.nodes {
				kubectl += fmt.Sprintf("  *workloadType=%s*) echo %s ;;\n", label, out)
			}
			if tc.kubectlErr {
				kubectl = "echo 'Unable to connect to the server' >&2; exit 1\n" + kubectl
			}
			write("kubectl", kubectl+"esac\n")
			script := cordonLines(testSetup(t)) + `echo "cordon=$ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS"`
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"),
				"ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING=", "ATE_API_POSTGRES_CLOUDSQL_INSTANCE=")
			if tc.env != "" {
				cmd.Env = append(cmd.Env, tc.env)
			}
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err == nil || strings.Contains(string(out), "cordon=") {
					t.Fatalf("a failed check did not stop the script:\n%s", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			wantCordon := "cordon=" + strconv.FormatBool(tc.want == SeparateSystemNodesLine)
			if !strings.Contains(string(out), tc.want) || !strings.Contains(string(out), wantCordon) {
				t.Errorf("got\n%s\nwant %q and %q", out, tc.want, wantCordon)
			}
		})
	}
}

// After a cordoned deploy the step fails, naming the node, unless every
// ate-api-server pod runs on an ate-system-infra node. An uncordoned deploy
// is not checked.
func TestPlacementCheckScript(t *testing.T) {
	for _, tc := range []struct {
		name string
		// cordon is ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS for the deploy.
		cordon string
		// pods is what the pod query prints: one node name per pod.
		pods string
		// labels maps a node to its ate.dev/workloadType label.
		labels     map[string]string
		kubectlErr bool
		wantErr    string
	}{
		{"on system nodes", "true", "sys-1\nsys-2\n", map[string]string{"sys-1": "ate-system-infra", "sys-2": "ate-system-infra"}, false, ""},
		{"one pod on a worker", "true", "sys-1\nworker-1\n", map[string]string{"sys-1": "ate-system-infra", "worker-1": "<no value>"}, false, "ate-api-server is running on node worker-1, which is not labeled ate.dev/workloadType=ate-system-infra"},
		{"no scheduled pod", "true", "\n", nil, false, "No scheduled ate-api-server pod"},
		{"kubectl fails", "true", "sys-1\n", map[string]string{"sys-1": "ate-system-infra"}, true, "Unable to connect"},
		// Not cordoned: kubectl would fail, so the check must not run.
		{"uncordoned", "false", "worker-1\n", nil, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			write := func(name, body string) {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The check inherits the step's KUBECONFIG; it has no
			// credentials of its own to fetch.
			write("gcloud", "echo \"unexpected gcloud $*\" >&2; exit 1\n")
			kubectl := "case \"$*\" in\n"
			kubectl += fmt.Sprintf("  'get pods -n ate-system -l app=ate-api-server '*) printf %%s %s ;;\n", ShellQuote(tc.pods))
			for node, label := range tc.labels {
				kubectl += fmt.Sprintf("  'get node %s '*) printf %%s %s ;;\n", node, ShellQuote(label))
			}
			kubectl += "  *) echo \"unexpected kubectl $*\" >&2; exit 1 ;;\nesac\n"
			if tc.kubectlErr {
				kubectl = "echo 'Unable to connect to the server' >&2; exit 1\n" + kubectl
			}
			write("kubectl", kubectl)
			script := "set -euo pipefail\nexport ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS=" + tc.cordon + placementLines(testSetup(t)) + "\necho done"
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if tc.wantErr != "" {
				if err == nil || strings.Contains(string(out), "done") || !strings.Contains(string(out), tc.wantErr) {
					t.Fatalf("err = %v, want a failure with %q:\n%s", err, tc.wantErr, out)
				}
				return
			}
			if err != nil || !strings.Contains(string(out), "done") {
				t.Fatalf("%v\n%s", err, out)
			}
			if checked := strings.Contains(string(out), PlacementLine); checked != (tc.cordon == "true") {
				t.Errorf("placement line printed = %v, want %v:\n%s", checked, tc.cordon == "true", out)
			}
		})
	}
}

// The deploy runs the placement check after ate-setup, skips pods that are
// terminating, and leaves it out entirely when system nodes are shared.
func TestDeployAteSystemChecksPlacement(t *testing.T) {
	b := NewBuilder("/tmp/substrate-pin", true)
	st := prebuiltSetup(t)
	script := strings.Join(b.DeployAteSystem(st).Argv, " ")
	deploy := strings.Index(script, "go run ./cmd/ate-setup deploy ate-system")
	check := strings.Index(script, "-l app=ate-api-server")
	if deploy < 0 || check < deploy {
		t.Errorf("placement check does not follow the deploy:\n%s", script)
	}
	if !strings.Contains(script, "deletionTimestamp") {
		t.Errorf("placement check does not skip terminating pods:\n%s", script)
	}
	st.SharedSystemNodes = true
	if script := strings.Join(b.DeployAteSystem(st).Argv, " "); strings.Contains(script, "app=ate-api-server") {
		t.Errorf("shared system nodes still check placement:\n%s", script)
	}
}

// The Filestore step must not change anything until it knows the overlay can
// be applied: the overlay's CSIDriverConfig is written against an API version
// the cluster may not serve (#114), and deploy.sh grants IAM before it
// applies. So the clone and the API check come first, and the managed addon
// update and deploy.sh after, in that order — with no gcloud at all ahead of
// the check.
func TestFilestoreScriptChecksTheAPIBeforeChangingAnything(t *testing.T) {
	script := NewBuilder(fakeCheckout(t), false).DeployFilestoreCSI(testSetup(t)).Argv[2]
	if strings.Contains(script, "git clone") {
		t.Errorf("Filestore script should fetch pinned commit %s instead of unpinned git clone:\n%s", FilestoreOverlayCommit, script)
	}
	last := -1
	for _, want := range []string{
		"trap 'exit 130' INT TERM",
		"fetch -q --depth 1 " + FilestoreOverlayRepo + " " + FilestoreOverlayCommit,
		"checkout -q FETCH_HEAD",
		`grep -rq "csi-drivers" "${SUBSTRATE_ROOT}/cmd/kubectl-ate"`,
		`go -C "${SUBSTRATE_ROOT}" build -o "${TMP_DIR}/bin/kubectl-ate" ./cmd/kubectl-ate`,
		"kubectl ate get csi-drivers -o json",
		"kubectl get crd csidriverconfigs.ate.dev",
		"gcloud container clusters describe",
		"\nchanged=true\n",
		"GcpFilestoreCsiDriver=DISABLED",
		FilestoreAddonOffLine,
		"unset GCP_SERVICE_ACCOUNT VOLUMEPOOL_LOCATION VOLUMEPOOL_NAME STORAGECLASS_NAME EXTERNAL_VOLUME_CLASS",
		"./deploy.sh --project-id",
		"FILESTORE_GSA=substrate-filestore-csi@'acme'.iam.gserviceaccount.com",
		"gcloud projects get-iam-policy",
	} {
		i := strings.Index(script, want)
		if i < 0 {
			t.Fatalf("script lacks %q:\n%s", want, script)
		}
		if i < last {
			t.Errorf("%q runs before the step that must precede it:\n%s", want, script)
		}
		last = i
	}
	// The one gcloud ahead of the check is the get-credentials that writes
	// the installer's own kubeconfig; it touches nothing on the cluster.
	st := testSetup(t)
	before := strings.Replace(script[:strings.Index(script, "kubectl ate get csi-drivers")], getCredentials(st.ProjectID, st.ClusterName, st.Zone, false), "", 1)
	if strings.Contains(before, "gcloud") {
		t.Errorf("gcloud runs before the API check:\n%s", script)
	}
}

// filestoreGrantCheck runs as written against a fake gcloud whose policy
// answers come from a script of per-call results. deploy.sh grants
// roles/file.editor right after creating the account and ignores the
// failure IAM propagation causes (kubernetes-sigs/gcp-filestore-csi-driver
// #1417), so the step reads the policy back: a grant that is there is left
// alone; one that is missing is re-granted and read again; one that never
// appears fails the step, naming the role, the account and the command.
func TestFilestoreGrantCheckRegrantsAMissingRole(t *testing.T) {
	bin := t.TempDir()
	// Each get-iam-policy call shifts one line off FAKE_POLICIES, in a
	// file so the count survives the subshell; add-iam-policy-binding and
	// every other call succeed silently. sleep is a no-op so the retry's
	// pauses do not slow the test.
	fake := `#!/bin/bash
echo "gcloud $*" >> "$CALLS"
case "$*" in
  *get-iam-policy*)
    answer=$(head -n 1 "$POLICIES")
    sed -i.bak '1d' "$POLICIES"
    [ -n "$answer" ] && echo "$answer"
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "gcloud"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	const gsa = "substrate-filestore-csi@acme.iam.gserviceaccount.com"
	run := func(policies ...string) (out string, calls string, err error) {
		dir := t.TempDir()
		policiesFile, callsFile := filepath.Join(dir, "policies"), filepath.Join(dir, "calls")
		if err := os.WriteFile(policiesFile, []byte(strings.Join(policies, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", "set -euo pipefail\nFILESTORE_PROJECT=acme\nFILESTORE_GSA="+gsa+"\n"+filestoreGrantCheck)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "POLICIES="+policiesFile, "CALLS="+callsFile)
		o, err := cmd.CombinedOutput()
		c, _ := os.ReadFile(callsFile)
		return string(o), string(c), err
	}
	const (
		read    = "gcloud projects get-iam-policy acme --flatten=bindings[].members --filter=bindings.role=roles/file.editor AND bindings.members=serviceAccount:" + gsa + " --format=value(bindings.role)"
		regrant = "gcloud projects add-iam-policy-binding acme --member=serviceAccount:" + gsa + " --role=roles/file.editor --condition=None --format=none"
	)

	out, calls, err := run("roles/file.editor")
	if err != nil {
		t.Fatalf("a granted role failed the check: %v\n%s", err, out)
	}
	if !strings.Contains(calls, read) || strings.Contains(calls, "add-iam-policy-binding") {
		t.Errorf("a granted role must be read once and not re-granted; calls:\n%s", calls)
	}
	if !strings.Contains(out, FilestoreGrantCheckLine+" ("+gsa+")...") || !strings.Contains(out, "roles/file.editor is granted to "+gsa+".") {
		t.Errorf("a passing check does not say so:\n%s", out)
	}

	out, calls, err = run("", "roles/file.editor")
	if err != nil {
		t.Fatalf("a role that appeared after the re-grant failed the check: %v\n%s", err, out)
	}
	if n := strings.Count(calls, regrant); n != 1 {
		t.Errorf("re-granted %d times, want 1; calls:\n%s", n, calls)
	}
	if n := strings.Count(calls, read); n != 2 {
		t.Errorf("read the policy %d times, want 2; calls:\n%s", n, calls)
	}
	if !strings.Contains(out, "kubernetes-sigs/gcp-filestore-csi-driver#1417") || !strings.Contains(out, "attempt 1 of 6") {
		t.Errorf("the re-grant does not say why:\n%s", out)
	}

	out, calls, err = run()
	if err == nil {
		t.Fatalf("a role that never appeared passed the check:\n%s", out)
	}
	if n := strings.Count(calls, regrant); n != 6 {
		t.Errorf("re-granted %d times, want 6; calls:\n%s", n, calls)
	}
	for _, want := range []string{
		"error: roles/file.editor is not granted to " + gsa + " on project acme after 6 attempts",
		"cannot create volumes",
		"gcloud projects add-iam-policy-binding acme --member=serviceAccount:" + gsa + " --role=roles/file.editor --condition=None",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("failure output lacks %q:\n%s", want, out)
		}
	}
}

// filestoreAPICheck runs as written against fake kubectl and kubectl-ate
// binaries. It verifies both Substrate v1.1+ (CsiDriver API + ExternalVolumes
// preview gate) and Substrate v1.0.x (CSIDriverConfig CRD version match),
// failing cleanly with FilestoreNothingChangedLine before touching the cluster
// or IAM when prerequisites are not met (#132, #148, #175).
func TestFilestoreAPICheckComparesTheOverlayWithTheCluster(t *testing.T) {
	type fakeOpts struct {
		apiVersion   string
		omitManifest bool
		served       string
		apiImage     string
		apiVer       string
		apiArgs      string
		apiDeployErr string
		crdErr       string
		ateMode      string // "", "v11", "v11_existing", "unimplemented", "old_err", "old_cmd", "old_help", "denied"
		withJQ       bool
	}
	runCase := func(t *testing.T, opts fakeOpts) (string, error) {
		t.Helper()
		bin := t.TempDir()
		fakeKubectl := `#!/bin/sh
if [ "$1" = "ate" ]; then
  case "$FAKE_ATE_MODE" in
    v11)
      printf '{"csiDrivers":[]}\n'
      exit 0
      ;;
    v11_existing)
      printf '{"csiDrivers":[{"metadata":{"name":"csi-filestore"}}]}\n'
      exit 0
      ;;
    unimplemented)
      echo 'rpc error: code = Unimplemented desc = unknown method ListCsiDrivers' >&2
      exit 1
      ;;
    old_err)
      echo 'unknown subcommand "csi-drivers"' >&2
      exit 1
      ;;
    old_cmd)
      echo 'unknown command "csi-drivers" for "kubectl-ate get"' >&2
      exit 1
      ;;
    old_help)
      echo 'Usage: kubectl ate get <resource>'
      exit 0
      ;;
    denied)
      echo 'rpc error: code = PermissionDenied desc = forbidden' >&2
      exit 1
      ;;
  esac
  exit 1
fi
if [ "$1" = "-n" ] && [ "$3" = "get" ] && [ "$4" = "deployment" ]; then
  if [ -n "$FAKE_API_DEPLOY_ERR" ]; then
    printf '%s\n' "$FAKE_API_DEPLOY_ERR" >&2
    exit 1
  fi
  if [ -z "$FAKE_API_IMAGE" ] && [ -z "$FAKE_API_ARGS" ]; then
    echo 'Error from server (NotFound): deployments.apps "ate-api-server" not found' >&2
    exit 1
  fi
  case "$*" in
    *".args"*)
      printf '%b' "$FAKE_API_ARGS"
      exit 0
      ;;
    *".image"*)
      printf '%s' "$FAKE_API_IMAGE"
      exit 0
      ;;
    *)
      exit 0
      ;;
  esac
fi
if [ "$1" = "-n" ] && [ "$3" = "exec" ]; then
  if [ -n "$FAKE_API_VERSION" ]; then
    printf '%s\n' "$FAKE_API_VERSION"
    exit 0
  fi
  exit 1
fi
if [ "$1" = "get" ] && [ "$2" = "deployment" ]; then
  if [ -n "$FAKE_API_IMAGE" ] || [ -n "$FAKE_API_ARGS" ]; then
    exit 0
  fi
  exit 1
fi
if [ -n "$FAKE_CRD_ERR" ]; then
  printf '%s\n' "$FAKE_CRD_ERR" >&2
  exit 1
fi
if [ -z "$FAKE_SERVED" ]; then
  echo 'Error from server (NotFound): customresourcedefinitions.apiextensions.k8s.io "csidriverconfigs.ate.dev" not found' >&2
  exit 1
fi
printf '%s' "$FAKE_SERVED"
`
		if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fakeKubectl), 0o755); err != nil {
			t.Fatal(err)
		}
		if opts.ateMode != "" {
			if err := os.WriteFile(filepath.Join(bin, "kubectl-ate"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if opts.withJQ {
			if err := os.WriteFile(filepath.Join(bin, "jq"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		overlay := t.TempDir()
		if !opts.omitManifest {
			apiVersion := opts.apiVersion
			if apiVersion == "" {
				apiVersion = "ate.dev/v1"
			}
			manifest := "# Substrate CSIDriverConfig (" + apiVersion + ").\napiVersion: " + apiVersion + "\nkind: CSIDriverConfig\n"
			if err := os.WriteFile(filepath.Join(overlay, "csi_driver_config.yaml"), []byte(manifest), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Keep /usr/bin:/bin so standard utilities (mktemp, awk, grep, cat) work
		// without picking up any real kubectl-ate from the host PATH.
		cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+filestoreAPICheck)
		cmd.Dir = overlay
		cmd.Env = append(os.Environ(),
			"PATH="+bin+":/usr/bin:/bin",
			"FAKE_SERVED="+opts.served,
			"FAKE_API_IMAGE="+opts.apiImage,
			"FAKE_API_VERSION="+opts.apiVer,
			"FAKE_API_ARGS="+opts.apiArgs,
			"FAKE_API_DEPLOY_ERR="+opts.apiDeployErr,
			"FAKE_CRD_ERR="+opts.crdErr,
			"FAKE_ATE_MODE="+opts.ateMode,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Substrate v1.1+ with ExternalVolumes enabled passes (even with leftover CRD
	// or existing csi-filestore when jq is on PATH).
	for _, tc := range []struct {
		name    string
		ateMode string
		apiArgs string
		served  string
		withJQ  bool
	}{
		{"--preview=ExternalVolumes", "v11", "--port=8080\n--preview=ExternalVolumes\n", "", false},
		{"--preview=ALL", "v11", "--preview=ALL\n", "v1 ", false},
		{"--preview list", "v11", "--preview=ActorIPv6,ExternalVolumes\n", "", false},
		{"--preview separate arg", "v11", "--preview\nExternalVolumes\n", "", false},
		{"existing csi-filestore with jq", "v11_existing", "--preview=ExternalVolumes\n", "", true},
	} {
		t.Run("v1.1 passes/"+tc.name, func(t *testing.T) {
			out, err := runCase(t, fakeOpts{
				ateMode:  tc.ateMode,
				apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.1.0-rc.1",
				apiArgs:  tc.apiArgs,
				served:   tc.served,
				withJQ:   tc.withJQ,
			})
			if err != nil {
				t.Fatalf("v1.1+ with %s failed: %v\n%s", tc.name, err, out)
			}
			if !strings.Contains(out, "Substrate v1.1+ CsiDriver API (ExternalVolumes enabled)") {
				t.Errorf("passing v1.1+ output lacks expected status:\n%s", out)
			}
		})
	}

	// Substrate v1.1+ without ExternalVolumes (including no --preview flag at all)
	// stops cleanly before mutating IAM/addon.
	for _, apiArgs := range []string{"--port=8080\n", "--port=8080\n--preview=\n", "--preview=ActorIPv6\n"} {
		out, err := runCase(t, fakeOpts{
			ateMode:  "v11",
			apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.1.0-rc.1",
			apiArgs:  apiArgs,
		})
		if err == nil {
			t.Fatalf("v1.1+ without ExternalVolumes (%q) passed:\n%s", apiArgs, out)
		}
		for _, want := range []string{
			"requires the ExternalVolumes preview gate",
			"ATE_PREVIEW=ExternalVolumes",
			FilestoreNothingChangedLine,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing ExternalVolumes output lacks %q:\n%s", want, out)
			}
		}
	}

	// Failing to inspect deployment/ate-api-server on v1.1+ must fail closed
	// rather than silently assuming ExternalVolumes is enabled.
	if out, err := runCase(t, fakeOpts{
		ateMode:      "v11",
		apiDeployErr: "Error from server (Forbidden): deployments.apps \"ate-api-server\" is forbidden",
	}); err == nil {
		t.Fatalf("v1.1+ failed deployment inspection passed:\n%s", out)
	} else {
		for _, want := range []string{"failed to inspect deployment/ate-api-server", "Forbidden", FilestoreNothingChangedLine} {
			if !strings.Contains(out, want) {
				t.Errorf("failed deployment inspection output lacks %q:\n%s", want, out)
			}
		}
	}

	// Empty or whitespace-only command/args output (e.g. missing container name
	// or broken jsonpath) must surface a distinct inspection error rather than
	// falsely reporting that ExternalVolumes is disabled.
	for _, apiArgs := range []string{"", "\n\n\n"} {
		out, err := runCase(t, fakeOpts{
			ateMode:  "v11",
			apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.1.0-rc.1",
			apiArgs:  apiArgs,
		})
		if err == nil {
			t.Fatalf("v1.1+ with empty api_args (%q) passed:\n%s", apiArgs, out)
		}
		for _, want := range []string{"could not read ate-api-server command/args", FilestoreNothingChangedLine} {
			if !strings.Contains(out, want) {
				t.Errorf("empty api_args (%q) output lacks %q:\n%s", apiArgs, want, out)
			}
		}
		if strings.Contains(out, "is not enabled on this cluster") {
			t.Errorf("empty api_args (%q) falsely reported ExternalVolumes disabled:\n%s", apiArgs, out)
		}
	}

	// Unexpected CsiDriver API probe failure (e.g. PermissionDenied) when
	// ate-api-server exists surfaces the real error cleanly; when ate-api-server
	// is NotFound (control plane not installed), prints the control-plane message.
	if out, err := runCase(t, fakeOpts{ateMode: "denied", apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.1.0-rc.1"}); err == nil {
		t.Fatalf("PermissionDenied probe passed:\n%s", out)
	} else if !strings.Contains(out, "PermissionDenied") || !strings.Contains(out, FilestoreNothingChangedLine) {
		t.Errorf("unexpected probe failure output:\n%s", out)
	}
	if out, err := runCase(t, fakeOpts{ateMode: "denied"}); err == nil {
		t.Fatalf("probe failure without control plane passed:\n%s", out)
	} else if !strings.Contains(out, "Substrate's control plane has to be on") || !strings.Contains(out, FilestoreNothingChangedLine) {
		t.Errorf("probe failure without control plane output:\n%s", out)
	}

	// Existing csi-filestore on v1.1+ without jq on PATH stops cleanly before mutating IAM/addon.
	t.Run("v1.1 existing csi-filestore without jq", func(t *testing.T) {
		bin := t.TempDir()
		// Mirror only the minimal utilities needed so jq is guaranteed absent.
		for _, tool := range []string{"mktemp", "cat", "rm"} {
			if p, err := exec.LookPath(tool); err == nil {
				_ = os.Symlink(p, filepath.Join(bin, tool))
			}
		}
		fakeKubectl := `#!/bin/sh
if [ "$1" = "ate" ]; then
  printf '{"csiDrivers":[{"metadata":{"name":"csi-filestore"}}]}\n'
  exit 0
fi
if [ "$1" = "-n" ] && [ "$3" = "get" ] && [ "$4" = "deployment" ]; then
  case "$*" in
    *".args"*) printf -- '--preview=ExternalVolumes\n' ;;
  esac
  exit 0
fi
exit 1
`
		if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fakeKubectl), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "kubectl-ate"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+filestoreAPICheck)
		cmd.Dir = t.TempDir()
		cmd.Env = []string{"PATH=" + bin}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("existing csi-filestore without jq passed:\n%s", out)
		}
		for _, want := range []string{"jq is required", FilestoreNothingChangedLine} {
			if !strings.Contains(string(out), want) {
				t.Errorf("missing jq failure output lacks %q:\n%s", want, out)
			}
		}
	})

	// Substrate v1.1+ cluster (upgraded with leftover CRD, or custom tag, or v10)
	// without a v1.1+ kubectl-ate must not fall back to the dead v1.0 CRD.
	for _, tc := range []struct {
		name    string
		opts    fakeOpts
		wantSub string
	}{
		{
			name:    "upgraded v1.1 tag without kubectl-ate",
			opts:    fakeOpts{served: "v1 ", apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.1.0-rc.1@sha256:abc"},
			wantSub: "kubectl-ate (v1.1+) is not available on PATH",
		},
		{
			name:    "upgraded v1.1 custom tag with old kubectl-ate",
			opts:    fakeOpts{served: "v1 ", apiImage: "us-west1-docker.pkg.dev/acme/mirror/ateapi:custom@sha256:abc", apiVer: "ateapi v1.1.0-rc.1 (9b84e8b)", ateMode: "old_err"},
			wantSub: "does not support 'csi-drivers'",
		},
		{
			name:    "upgraded v1.1 with older Cobra unknown command error",
			opts:    fakeOpts{served: "v1 ", apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.1.0-rc.1", ateMode: "old_cmd"},
			wantSub: "does not support 'csi-drivers'",
		},
		{
			name:    "v10.0.0 with old help-printing kubectl-ate",
			opts:    fakeOpts{served: "v1 ", apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v10.0.0", ateMode: "old_help"},
			wantSub: "cluster runs Substrate v10.0.0",
		},
		{
			name:    "fresh v1.1 source build without CRD or kubectl-ate",
			opts:    fakeOpts{apiImage: "us-west1-docker.pkg.dev/acme/ate-images/ateapi@sha256:abc"},
			wantSub: "kubectl-ate (v1.1+) was not found on PATH",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runCase(t, tc.opts)
			if err == nil {
				t.Fatalf("%s passed unexpectedly:\n%s", tc.name, out)
			}
			for _, want := range []string{tc.wantSub, FilestoreNothingChangedLine} {
				if !strings.Contains(out, want) {
					t.Errorf("%s output lacks %q:\n%s", tc.name, want, out)
				}
			}
		})
	}

	// Substrate v1.0.x paths: both with v1.1 kubectl-ate (Unimplemented) and without kubectl-ate.
	for _, ateMode := range []string{"", "unimplemented"} {
		out, err := runCase(t, fakeOpts{apiVersion: "ate.dev/v1", served: "v1 ", ateMode: ateMode})
		if err != nil {
			t.Errorf("v1.0.x cluster (ateMode=%q) failed: %v\n%s", ateMode, err, out)
		} else if !strings.Contains(out, "serves csidriverconfigs.ate.dev as: v1\n") {
			t.Errorf("v1.0.x passing check lacks served version:\n%s", out)
		}
	}

	// Pre-v1.0 cluster (v1alpha1 only) vs v1 overlay fails cleanly.
	out, err := runCase(t, fakeOpts{apiVersion: "ate.dev/v1", served: "v1alpha1 "})
	if err == nil {
		t.Fatalf("an overlay on v1 passed a cluster serving only v1alpha1:\n%s", out)
	}
	for _, want := range []string{
		FilestoreAPICheckLine,
		"written against ate.dev/v1, but this cluster serves csidriverconfigs.ate.dev as: v1alpha1",
		FilestoreNothingChangedLine,
		"pinned Filestore overlay requires ate.dev/v1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("version mismatch output lacks %q:\n%s", want, out)
		}
	}
	if out, err := runCase(t, fakeOpts{apiVersion: "ate.dev/v1alpha1", served: "v1alpha1 v1 "}); err != nil {
		t.Errorf("a cluster serving both versions failed: %v\n%s", err, out)
	}
	if out, err := runCase(t, fakeOpts{}); err == nil || !strings.Contains(out, "Substrate's control plane has to be on") {
		t.Errorf("a cluster without Substrate installed: err=%v\n%s", err, out)
	}
	// Non-NotFound kubectl error surfaces the real error.
	for _, errMsg := range []string{
		"Error from server (Forbidden): cannot get crds",
		`error: context "missing" not found`,
	} {
		if out, err := runCase(t, fakeOpts{apiImage: "ghcr.io/agent-substrate/substrate/ateapi:v1.0.0", crdErr: errMsg}); err == nil {
			t.Fatalf("error %q passed:\n%s", errMsg, out)
		} else if !strings.Contains(out, errMsg) || !strings.Contains(out, FilestoreNothingChangedLine) {
			t.Errorf("kubectl error %q was misreported:\n%s", errMsg, out)
		}
	}
	if out, err := runCase(t, fakeOpts{apiVersion: "storage.k8s.io/v1", served: "v1 "}); err == nil || !strings.Contains(out, "could not read the CSIDriverConfig apiVersion") || !strings.Contains(out, FilestoreNothingChangedLine) {
		t.Errorf("an overlay whose CSIDriverConfig is not on ate.dev: err=%v\n%s", err, out)
	}
	if out, err := runCase(t, fakeOpts{omitManifest: true, served: "v1 "}); err == nil || !strings.Contains(out, "could not read the CSIDriverConfig apiVersion") || !strings.Contains(out, FilestoreNothingChangedLine) {
		t.Errorf("a missing csi_driver_config.yaml must still emit FilestoreNothingChangedLine: err=%v\n%s", err, out)
	}
}

func TestFilestoreAPIArgsJSONPath(t *testing.T) {
	// Guard against the kubectl JSONPath pitfall where {.} inside {range ...[*]}
	// evaluates to empty string instead of the current element ({@}). See #183.
	if strings.Contains(filestoreAPIArgsJSONPath, "{.}") {
		t.Fatalf("filestoreAPIArgsJSONPath uses {.} instead of {@}: %s", filestoreAPIArgsJSONPath)
	}
	if !strings.Contains(filestoreAPIArgsJSONPath, "{@}") {
		t.Fatalf("filestoreAPIArgsJSONPath does not use {@}: %s", filestoreAPIArgsJSONPath)
	}

	kubectlPath, err := exec.LookPath("kubectl")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("kubectl not on PATH in CI; offline JSONPath evaluation is required: %v", err)
		}
		t.Skip("kubectl not on PATH; skipping offline JSONPath evaluation")
	}

	for _, tc := range []struct {
		name     string
		manifest string
		want     string
	}{
		{
			name: "args only with sidecar container ignored",
			manifest: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: ate-api-server
  namespace: ate-system
spec:
  template:
    spec:
      containers:
      - name: ate-api-server
        args:
        - --port=8080
        - --preview=ExternalVolumes
      - name: sidecar
        args:
        - --preview=ALL
`,
			want: "--port=8080\n--preview=ExternalVolumes\n",
		},
		{
			name: "command and args both populated",
			manifest: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: ate-api-server
  namespace: ate-system
spec:
  template:
    spec:
      containers:
      - name: ate-api-server
        command:
        - /ko-app/ateapi
        - --preview=ExternalVolumes
        args:
        - --port=8080
`,
			want: "/ko-app/ateapi\n--preview=ExternalVolumes\n--port=8080\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(kubectlPath, "annotate", "--local", "-f", "-", "substrate-gke.test/check=ok", "-o", "jsonpath="+filestoreAPIArgsJSONPath)
			cmd.Env = append(os.Environ(), "KUBECONFIG=/dev/null")
			cmd.Stdin = strings.NewReader(tc.manifest)
			out, err := cmd.Output()
			if err != nil {
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					t.Fatalf("kubectl offline jsonpath failed: %v\n%s", err, ee.Stderr)
				}
				t.Fatalf("kubectl offline jsonpath failed: %v", err)
			}
			if string(out) != tc.want {
				t.Errorf("jsonpath output = %q, want %q", string(out), tc.want)
			}
		})
	}
}

func TestExternalVolumesEnabled(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want bool
	}{
		{"", false},
		{"ActorIPv6", false},
		{"externalvolumes", false},
		{"all", false},
		{"ExternalVolumes", true},
		{" ExternalVolumes ", true},
		{"ActorIPv6, ExternalVolumes", true},
		{"ALL", true},
		{"ActorIPv6,ALL", true},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv("ATE_PREVIEW", tc.env)
			if got := ExternalVolumesEnabled(); got != tc.want {
				t.Errorf("ExternalVolumesEnabled() with ATE_PREVIEW=%q = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

func TestTargetIsV11OrLater(t *testing.T) {
	// Managed pin defaults to v1.1.0.
	st := testSetup(t)
	b := NewBuilder(filepath.Join(t.TempDir(), "substrate-pin"), true)
	if !TargetIsV11OrLater(b, st) {
		t.Fatal("managed v1.1.0 pin should report TargetIsV11OrLater=true")
	}

	// Prebuilt v1.0.0 reports false; v1.1.0-rc.1 reports true.
	stPre := testSetup(t)
	stPre.ImageRepo, stPre.ImageTag = ReleaseRepo, "v1.0.0"
	if TargetIsV11OrLater(b, stPre) {
		t.Fatal("prebuilt v1.0.0 should report TargetIsV11OrLater=false")
	}
	stPre.ImageTag = "v1.1.0-rc.1"
	if !TargetIsV11OrLater(b, stPre) {
		t.Fatal("prebuilt v1.1.0-rc.1 should report TargetIsV11OrLater=true")
	}

	// Source build from a non-pin commit resolved with NoCSIDriverConfig=true.
	bBranch := NewBuilder(filepath.Join(t.TempDir(), "substrate-pin"), true)
	bBranch.UseSource(Revision{Repo: RepoURL, Commit: strings.Repeat("b", 40), NoCSIDriverConfig: true})
	if !TargetIsV11OrLater(bBranch, st) {
		t.Fatal("source revision with NoCSIDriverConfig=true should report TargetIsV11OrLater=true")
	}

	// Local --substrate-root checkout: detected from generated CRD files on disk.
	v10Tree := fakeCheckout(t)
	if err := os.MkdirAll(filepath.Join(v10Tree, GeneratedCRDsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v10Tree, CSIDriverConfigCRD), []byte("kind: CustomResourceDefinition\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if TargetIsV11OrLater(NewBuilder(v10Tree, false), st) {
		t.Fatal("local v1.0 checkout with CSIDriverConfigCRD should report TargetIsV11OrLater=false")
	}

	v11Tree := fakeCheckout(t)
	if err := os.MkdirAll(filepath.Join(v11Tree, GeneratedCRDsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if !TargetIsV11OrLater(NewBuilder(v11Tree, false), st) {
		t.Fatal("local v1.1 checkout without CSIDriverConfigCRD should report TargetIsV11OrLater=true")
	}
}

// ListInstalls offers the records ate-setup wrote, newest first: by when
// each says it was written, else by the file's time. A record without a
// gcp block is read off its file name; a file that is no record is left
// out, and so is a directory nothing was recorded in.
func TestListInstallsOrdersRecordsNewestFirst(t *testing.T) {
	records := t.TempDir()
	t.Setenv("ATE_RECORD_DIR", records)
	dir := filepath.Join(records, "installs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string, mtime time.Time) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if !mtime.IsZero() {
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("gke_acme_us-west1-c_alpha.yaml", "cluster:\n  substrateVersion: v1.0.0\n  writtenAt: \"2026-10-01T10:00:00Z\"\n  writtenBy: ate-setup go.ate.dev/substrate.Version=(devel) commit=unknown\n    darwin/arm64\ngcp:\n  clusterLocation: us-west1-c\n  clusterName: alpha\n  projectID: acme\nkind: SubstrateInstall\n", time.Time{})
	write("gke_acme_us-east4-a_zeta.yaml", "cluster:\n  writtenAt: \"2026-11-01T10:00:00Z\"\ngcp:\n  clusterLocation: us-east4-a\n  clusterName: zeta\n  projectID: acme\nimages:\n  repo: registry.example.com/substrate\n", time.Time{})
	// Neither a gcp block nor writtenAt: the file's name and time stand in.
	write("gke_other_europe-west4_byname.yaml", "kind: SubstrateInstall\n", time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	write("notes.yaml", "kind: Notes\n", time.Time{})
	write("gke_acme_us-west1-c_alpha.txt", "", time.Time{})
	if err := os.Mkdir(filepath.Join(dir, "gke_a_b_c.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := ListInstalls()
	var names []string
	for _, in := range got {
		names = append(names, in.ClusterName)
	}
	if want := []string{"zeta", "byname", "alpha"}; !slices.Equal(names, want) {
		t.Fatalf("ListInstalls = %v, want %v", names, want)
	}
	if in := got[2]; in.ProjectID != "acme" || in.Location != "us-west1-c" ||
		!in.WrittenAt.Equal(time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)) || in.Path != filepath.Join(dir, "gke_acme_us-west1-c_alpha.yaml") {
		t.Errorf("alpha's record misread: %+v", in)
	}
	if in := got[1]; in.ProjectID != "other" || in.Location != "europe-west4" ||
		!in.WrittenAt.Equal(time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a record without a gcp block should be read off its name and time: %+v", in)
	}

	t.Setenv("ATE_RECORD_DIR", filepath.Join(records, "missing"))
	if got := ListInstalls(); got != nil {
		t.Errorf("a directory nothing was recorded in should list nothing: %+v", got)
	}
}

// Every step that reaches the cluster does so through the installer's own
// kubeconfig for it, exported before anything that could read or write a
// kubeconfig — kubectl, ate-setup, or a script that runs them — so the user's
// ~/.kube/config is never written and their current context never moves.
// It is one file for every step and for the pasted teardown, not a throwaway
// per step: ate-setup records the KUBECONFIG it ran with, and the upgrade
// runbook's --config reads that record back long after the step is gone.
func TestClusterStepsUseTheInstallersKubeconfig(t *testing.T) {
	st := testSetup(t)
	micro := testSetup(t)
	micro.SandboxClass, micro.MicroVMDeployed = state.SandboxMicroVM, true
	b := NewBuilder(fakeCheckout(t), false)

	path := KubeconfigPath(st.ProjectID, st.ClusterName, st.Zone)
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	// Named for the context gcloud writes, which also names ate-setup's record.
	if want := filepath.Join(cache, "substrate-gke", "kubeconfig", "gke_acme_us-west1-c_substrate-test.yaml"); path != want {
		t.Errorf("KubeconfigPath = %s, want %s", path, want)
	}
	export := "export KUBECONFIG=" + ShellQuote(path)
	for _, spec := range []execx.Spec{
		b.DeployAteSystem(st),
		b.DeployDemo(st, "counter"),
		b.InstallMicroVMDeps(micro),
		b.DeployDemo(micro, "counter"),
		b.DeployFilestoreCSI(st),
		b.Verify(st),
		b.DeleteAteSystem(st.ProjectID, st.ClusterName, st.Zone, false),
	} {
		script := spec.Argv[len(spec.Argv)-1]
		at := strings.Index(script, export)
		if at < 0 {
			t.Errorf("%s: does not export the installer's kubeconfig:\n%s", spec.Label, script)
			continue
		}
		for _, reach := range []string{"kubectl", "ate-setup", "deploy.sh", "install-ate.sh", legacyMicroVMScript} {
			if i := strings.Index(script, reach); i >= 0 && i < at {
				t.Errorf("%s: %q runs before the kubeconfig export:\n%s", spec.Label, reach, script)
			}
		}
		if strings.Contains(script, "kubeconfig_dir") {
			t.Errorf("%s: fetches credentials into a throwaway kubeconfig, which ate-setup would record:\n%s", spec.Label, script)
		}
		if err := exec.Command("bash", "-n", "-c", script).Run(); err != nil {
			t.Errorf("%s: script is not valid shell: %v\n%s", spec.Label, err, script)
		}
	}
	// The pasted teardown sets it on the command alone, so the pasting shell
	// keeps whatever kubeconfig it had.
	for name, cmd := range map[string]string{
		"teardown":          b.TeardownCommand(st, ""),
		"explicit teardown": b.TeardownCommand(st, "/tmp/substrate"),
	} {
		if !strings.Contains(cmd, "KUBECONFIG="+ShellQuote(path)+" PROJECT_ID=") || strings.Contains(cmd, "export") {
			t.Errorf("%s does not name the installer's kubeconfig for ate-setup alone:\n%s", name, cmd)
		}
	}
	// What the completion screen and the exit summary hand the user: the
	// same file, and the gcloud alternative that writes their own.
	if lead, _ := b.NextSteps(st); lead != export {
		t.Errorf("next steps lead = %q, want %q", lead, export)
	}
	if got, want := GetCredentialsCommand(st), "gcloud container clusters get-credentials 'substrate-test' --location 'us-west1-c' --project 'acme'"; got != want {
		t.Errorf("GetCredentialsCommand = %q, want %q", got, want)
	}
	st.ClusterIsNew = false
	st.ClusterDNSEndpoint = true
	if got, want := GetCredentialsCommand(st), "gcloud container clusters get-credentials 'substrate-test' --location 'us-west1-c' --project 'acme' --dns-endpoint"; got != want {
		t.Errorf("GetCredentialsCommand (dns endpoint) = %q, want %q", got, want)
	}
}
