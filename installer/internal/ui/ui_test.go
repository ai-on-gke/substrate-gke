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

package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/ai-on-gke/substrate-gke/installer/internal/doctor"
	"github.com/ai-on-gke/substrate-gke/installer/internal/execx"
	"github.com/ai-on-gke/substrate-gke/installer/internal/gcp"
	"github.com/ai-on-gke/substrate-gke/installer/internal/snapshot"
	"github.com/ai-on-gke/substrate-gke/installer/internal/state"
	"github.com/ai-on-gke/substrate-gke/installer/internal/steps"
)

// pump runs the model synchronously: it feeds msg, executes every returned
// command inline, and keeps going until the queue drains. Cursor blink
// messages are dropped so text inputs cannot loop forever.
func pump(t *testing.T, app *App, first tea.Msg) {
	t.Helper()
	queue := []tea.Msg{first}
	deadline := time.Now().Add(30 * time.Second)
	for steps := 0; len(queue) > 0; steps++ {
		if steps > 20000 || time.Now().After(deadline) {
			t.Fatalf("pump did not converge (step %v)", app.mach.Current())
		}
		msg := queue[0]
		queue = queue[1:]
		_, cmd := app.Update(msg)
		queue = append(queue, runCmd(cmd)...)
	}
}

// runCmd executes a command tree and returns the produced messages.
func runCmd(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			out = append(out, runCmd(c)...)
		}
		return out
	}
	if strings.Contains(fmt.Sprintf("%T", msg), "BlinkMsg") {
		return nil
	}
	return []tea.Msg{msg}
}

func key(s string) tea.Msg {
	if len(s) == 1 {
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "ctrl+c":
		return tea.KeyMsg{Type: tea.KeyCtrlC}
	default:
		panic("unknown key " + s)
	}
}

// testClientID stands in for a client SPIFFE ID typed at the IngressClients
// step.
const testClientID = "spiffe://cluster.local/ns/shop/sa/frontend"

// testImageRepo and testImageTag stand in for a published image set other than
// the release the pre-built track offers, so the walks replace its defaults.
const (
	testImageRepo = "registry.example.com/substrate"
	testImageTag  = "v0.6.0"
)

// typeReleaseImages fills the pre-built track's registry and tag and accepts
// the manifest commit, from the registry field to the next step. Each value
// goes in as one pasted key message rather than a message per character:
// every message is a full pump through the app, and the walks that call this
// would otherwise push the package past go test's 10 minute default.
func typeReleaseImages(t *testing.T, app *App) {
	t.Helper()
	clearField(t, app)
	typeText(t, app, testImageRepo)
	pump(t, app, key("enter"))
	clearField(t, app)
	typeText(t, app, testImageTag)
	pump(t, app, key("enter"))
	pump(t, app, key("enter"))
}

// clearField empties the images step's focused field, which the pre-built
// track prefills with the release it offers, so text typed next replaces it.
func clearField(t *testing.T, app *App) {
	t.Helper()
	scr, ok := app.cur.(*imagesScreen)
	if !ok {
		t.Fatalf("clearField on %T, want the images step", app.cur)
	}
	scr.fields[scr.focus].SetValue("")
}

func testApp(t *testing.T) *App {
	t.Helper()
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
		Checks:  doctor.Checks(t.TempDir(), true),
		DryRun:  true,
	}
	return NewApp(deps)
}

// TestDryRunWizardEndToEnd walks the whole flow: welcome → doctor → project
// → cluster (existing, substrate-ready) → provision → control plane →
// autoscaling (skip) → demo (skip) → complete.
func TestDryRunWizardEndToEnd(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}

	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}

	press("enter") // welcome → doctor
	if app.mach.Current() != state.CheckSetup {
		t.Fatalf("after welcome: %v", app.mach.Current())
	}
	press("enter") // doctor → images
	if app.mach.Current() != state.Images {
		t.Fatalf("after doctor: %v", app.mach.Current())
	}
	// Take the pre-built images: enter picks them, then a registry and tag are
	// typed and the offered commit is accepted. Nothing is built, so the
	// project is never asked for a registry to push to.
	press("enter")
	typeReleaseImages(t, app)
	if app.mach.Current() != state.Project {
		t.Fatalf("after images: %v", app.mach.Current())
	}
	if app.deps.Setup.ImageRepo != testImageRepo || app.deps.Setup.ImageTag != testImageTag {
		t.Fatalf("images step did not record the release: %+v", app.deps.Setup)
	}
	// Project ID was prefilled by the dry-run gcloud client; enter moves
	// focus to zone, then snapshot bucket, then validates and advances.
	press("enter", "enter", "enter")
	if app.mach.Current() != state.Cluster {
		t.Fatalf("after project: %v", app.mach.Current())
	}
	if app.deps.Setup.ProjectNumber == "" {
		t.Fatal("project number not resolved")
	}
	press("1", "enter") // pick the substrate-ready cluster
	if app.mach.Current() != state.Provision {
		t.Fatalf("after cluster: %v", app.mach.Current())
	}
	if app.deps.Setup.ClusterIsNew {
		t.Fatal("picked an existing cluster, ClusterIsNew must be false")
	}
	press("enter") // bootstrap finished (dry-run) → ingress clients
	if app.mach.Current() != state.IngressClients {
		t.Fatalf("after provision: %v", app.mach.Current())
	}
	typeText(t, app, testClientID)
	press("enter") // → control plane starts
	if app.deps.Setup.IngressAllowedSPIFFEIDs[0] != testClientID {
		t.Fatalf("allowlist = %v, want %s", app.deps.Setup.IngressAllowedSPIFFEIDs, testClientID)
	}
	if app.mach.Current() != state.ControlPlane {
		t.Fatalf("after provision: %v", app.mach.Current())
	}
	press("enter") // deploy finished → filestore CSI
	if app.mach.Current() != state.FilestoreCSI {
		t.Fatalf("after control plane: %v", app.mach.Current())
	}
	press("s") // skip filestore CSI → autoscaling
	if app.mach.Current() != state.Autoscaling {
		t.Fatalf("after filestore: %v", app.mach.Current())
	}
	press("s") // skip autoscaling → sandbox runtime
	if app.mach.Current() != state.Sandbox {
		t.Fatalf("after autoscaling: %v", app.mach.Current())
	}
	press("enter") // gVisor is the default choice → complete: `make run` has no demo step
	if app.mach.Current() != state.Complete {
		t.Fatalf("after sandbox: %v", app.mach.Current())
	}
	if app.deps.Setup.SandboxClass != state.SandboxGVisor {
		t.Fatalf("SandboxClass = %q, want %q", app.deps.Setup.SandboxClass, state.SandboxGVisor)
	}
	if !app.Completed {
		t.Fatal("Completed not set")
	}
	if view := app.View(); !strings.Contains(view, "SUBSTRATE IS ON") {
		t.Fatal("final view missing completion banner")
	}
}

// TestCreateNewClusterPath exercises the create-new branch, deploy of
// filestore CSI, and deploy of the demo.
func TestCreateNewClusterPath(t *testing.T) {
	app := testApp(t)
	app.deps.Setup.DemoMode = true
	app.mach.SetOrder(state.DemoOrder)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}

	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}

	press("enter") // welcome
	press("enter") // doctor
	press("enter") // images: pre-built
	typeReleaseImages(t, app)
	press("enter", "enter", "enter") // project fields (pid, zone, bucket)
	press("7", "enter")              // "create a new cluster" row (6 clusters + create)
	pump(t, app, key("enter"))       // accept the default name
	if app.mach.Current() != state.Provision {
		t.Fatalf("after cluster create: %v", app.mach.Current())
	}
	if !app.deps.Setup.ClusterIsNew {
		t.Fatal("ClusterIsNew must be true")
	}
	press("enter", "enter", "enter") // provision, the demo drivers' IDs, control plane
	if app.mach.Current() != state.FilestoreCSI {
		t.Fatalf("after control plane: %v", app.mach.Current())
	}
	press("1", "enter") // deploy the filestore csi driver (dry-run)
	press("enter")      // filestore finished → autoscaling
	if !app.deps.Setup.FilestoreCSIDeployed {
		t.Fatal("FilestoreCSIDeployed not set")
	}
	press("s") // skip autoscaling → sandbox runtime
	if app.mach.Current() != state.Sandbox {
		t.Fatalf("after autoscaling: %v", app.mach.Current())
	}
	press("enter") // gVisor is the default choice → demo
	if app.mach.Current() != state.Demo {
		t.Fatalf("after sandbox: %v", app.mach.Current())
	}
	press("1", "enter") // deploy the counter demo (dry-run)
	press("enter")      // demo finished → complete
	if app.mach.Current() != state.Complete {
		t.Fatalf("after demo deploy: %v", app.mach.Current())
	}
	if !app.deps.Setup.DemoDeployed {
		t.Fatal("DemoDeployed not set")
	}
}

// Skipping the demo must not leave the completion screen walking the user
// through counter commands that point at nothing.
func TestCompleteScreenShowsDemoStepsOnlyWhenDeployed(t *testing.T) {
	deps := &Deps{Setup: state.NewSetup(), Builder: snapshot.NewBuilder(t.TempDir(), false)}
	scr := newCompleteScreen(deps)

	if out := scr.View(100); strings.Contains(out, "kubectl ate create") {
		t.Errorf("demo steps shown though the demo was skipped:\n%s", out)
	}
	deps.Setup.DemoDeployed = true
	if out := scr.View(100); !strings.Contains(out, "kubectl ate create") {
		t.Errorf("demo steps missing after the demo was deployed:\n%s", out)
	}
}

// The control-plane step and the completion screen name only the gateways
// the run installs, and name the variable that left one out.
func TestScreensNameOnlyTheInstalledGateways(t *testing.T) {
	t.Setenv("ATE_CREDENTIAL_PROVIDER", "")
	const (
		provider   = "Egress credential provider:"
		allowlist  = "Ingress router allowlist:"
		noRouter   = "Ingress router: skipped (" + snapshot.NoAtenetRouterEnv + ")"
		noEgress   = "Egress gateway: skipped (" + snapshot.NoAtenetEgressEnv + ")"
		routerNote = "The ingress router admits only clients"
		routerGone = "atenet-router is not installed (" + snapshot.NoAtenetRouterEnv + ")"
		egressGone = "atenet-egress and the bundled credential provider are not installed (" + snapshot.NoAtenetEgressEnv + ")"
	)
	for _, tc := range []struct {
		name           string
		router, egress bool // the skips
		// What the control-plane step and the completion screen say, and
		// what they must not.
		deploy, deployNot     []string
		complete, completeNot []string
	}{
		{
			name:   "both installed",
			deploy: []string{"controller, atenet, and atelet", "controller, atenet, atelet", provider, allowlist}, deployNot: []string{"skipped"},
			complete: []string{routerNote, routerAuthDoc}, completeNot: []string{"not installed"},
		},
		{
			name: "router skipped", router: true,
			deploy: []string{"controller, atenet-egress, and atelet", "controller, atenet-egress, atelet", provider, noRouter}, deployNot: []string{allowlist, noEgress},
			complete: []string{routerGone}, completeNot: []string{routerNote, routerAuthDoc, egressGone},
		},
		{
			name: "egress skipped", egress: true,
			deploy: []string{"controller, atenet-router, and atelet", "controller, atenet-router, atelet", allowlist, noEgress}, deployNot: []string{provider, noRouter},
			complete: []string{routerNote, routerAuthDoc, egressGone}, completeNot: []string{routerGone},
		},
		{
			name: "both skipped", router: true, egress: true,
			deploy: []string{"controller, and atelet", "controller, atelet", noRouter, noEgress}, deployNot: []string{provider, allowlist},
			complete: []string{routerGone, egressGone}, completeNot: []string{routerNote, routerAuthDoc},
		},
	} {
		for _, prebuilt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, prebuilt=%v", tc.name, prebuilt), func(t *testing.T) {
				deps := &Deps{Setup: state.NewSetup(), Runner: execx.DryRun{Delay: time.Millisecond}, Builder: snapshot.NewBuilder(t.TempDir(), false)}
				deps.Setup.NoAtenetRouter, deps.Setup.NoAtenetEgress = tc.router, tc.egress
				if prebuilt {
					deps.Setup.ImageRepo, deps.Setup.ImageTag = testImageRepo, testImageTag
				}
				for _, scr := range []struct {
					name      string
					view      string
					want, not []string
				}{
					{"control-plane step", newControlPlaneScreen(deps).View(120), tc.deploy, tc.deployNot},
					{"completion screen", newCompleteScreen(deps).View(120), tc.complete, tc.completeNot},
				} {
					view := flat(scr.view)
					for _, want := range scr.want {
						if !strings.Contains(view, want) {
							t.Errorf("%s lacks %q:\n%s", scr.name, want, view)
						}
					}
					for _, not := range scr.not {
						if strings.Contains(view, not) {
							t.Errorf("%s says %q:\n%s", scr.name, not, view)
						}
					}
				}
			})
		}
	}
}

// TestViewsRenderAtEveryStep guards against panics in any screen's View.
func TestViewsRenderAtEveryStep(t *testing.T) {
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
		Checks:  doctor.Checks(t.TempDir(), true),
		DryRun:  true,
	}
	deps.Setup.ProjectID = "acme"
	app := NewApp(deps)
	app.width, app.height = 100, 35
	for _, s := range state.Order {
		scr := app.screenFor(s)
		if out := scr.View(80); out == "" {
			t.Errorf("step %v renders empty", s)
		}
	}
}

func TestClusterSelectionUpdatesDerivedBucket(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}

	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}

	press("enter") // welcome
	press("enter") // doctor
	press("enter") // images: pre-built
	typeReleaseImages(t, app)
	press("enter", "enter", "enter") // project fields (pid, zone, bucket)
	// Pick row 4: substrate-ga (ready, goes straight through)
	press("4", "enter")

	if app.deps.Setup.ClusterName != "substrate-ga" {
		t.Fatalf("ClusterName = %q, want substrate-ga", app.deps.Setup.ClusterName)
	}
	// The cluster name is part of the derivation: two clusters in one
	// project and zone must never share a snapshot bucket. The full
	// derivation has 58 characters, past setup-gcp's 56, so it is truncated
	// and suffixed with a hash.
	wantBucket := "ate-snapshots-my-substrate-project-substrate-ga-81bde5bb"
	if app.deps.Setup.BucketName != wantBucket {
		t.Fatalf("BucketName = %q, want %q", app.deps.Setup.BucketName, wantBucket)
	}
}

func TestCustomBucketNameQuickstartTrack(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}

	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}

	// Welcome: Quickstart (enter)
	press("enter")
	// Doctor: continue (enter)
	press("enter")
	// Images: pre-built, a registry and tag, and the offered commit
	press("enter")
	typeReleaseImages(t, app)
	// Project screen:
	// fields: 0:ProjectID, 1:Zone, 2:Bucket
	press("enter", "enter")
	for _, r := range "my-custom-bucket" {
		pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	press("enter") // submit from field 2

	// Cluster screen: pick row 2 (legacy-prod)
	press("2", "enter")
	press("y")

	if app.deps.Setup.BucketName != "my-custom-bucket" {
		t.Fatalf("BucketName = %q, want my-custom-bucket", app.deps.Setup.BucketName)
	}
}

func TestCustomBucketNameAdvancedTrack(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}

	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}

	// Welcome: select Advanced track (row 2)
	press("2", "enter")
	// Doctor: continue
	press("enter")
	// Images: build from source, keeping the pinned commit the screen offers.
	// Only this path asks for a registry.
	press("2", "enter")
	press("enter")
	// Project screen in Advanced track:
	// fields: 0:ProjectID, 1:Zone, 2:Bucket, 3:MachineType, 4:Network,
	// 5:Subnetwork, 6:ClusterVersion, 7:ReleaseChannel, 8:SeparateSystemNodes,
	// 9:Repo, 10:RepositoryName
	press("enter", "enter")
	for _, r := range "my-custom-bucket" {
		pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	press("enter", "enter", "enter", "enter", "enter", "enter", "enter", "enter", "enter") // submit from field 10

	// Cluster screen: pick row 2 (legacy-prod)
	press("2", "enter")
	press("y")

	if app.deps.Setup.BucketName != "my-custom-bucket" {
		t.Fatalf("BucketName = %q, want my-custom-bucket", app.deps.Setup.BucketName)
	}
}

// The registry is only ever pushed to by a build from source, and the release
// registry is pull-only, so a pre-built install must not be asked for one.
func TestAdvancedProjectScreenAsksForARegistryOnlyWhenBuilding(t *testing.T) {
	labels := func(prebuilt bool) []string {
		app := testApp(t)
		app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
		app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: snapshot.Commit})
		app.deps.Setup.Track = state.TrackAdvanced
		if prebuilt {
			app.deps.Setup.ImageRepo, app.deps.Setup.ImageTag = testImageRepo, testImageTag
		}
		var out []string
		for _, f := range newProjectScreen(app.deps).fields {
			out = append(out, f.label)
		}
		return out
	}
	source, prebuilt := labels(false), labels(true)
	for _, registry := range []string{"Image registry (leave empty for default)", "Artifact Registry repository (leave empty for default)"} {
		if !slices.Contains(source, registry) {
			t.Errorf("a source build must be asked where to push: %v", source)
		}
		if slices.Contains(prebuilt, registry) {
			t.Errorf("a pre-built install pushes nothing: %v", prebuilt)
		}
	}
}

type permissionTransport func(*http.Request) (*http.Response, error)

func (f permissionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProjectRequestsRepositoryPermissionsOnlyWhenCreating(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gcloud"), []byte("#!/bin/sh\necho 12345\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	client := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = client })
	http.DefaultClient = &http.Client{Transport: permissionTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"permissions":[]}`
		switch r.URL.Host {
		case "cloudbilling.googleapis.com":
			body = `{"billingEnabled":true}`
		case "serviceusage.googleapis.com":
			body = `{"state":"ENABLED"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for _, tc := range []struct {
		name, savedRegistry, typedRegistry string
		prebuilt, want                     bool
	}{
		{"default source", "", "", false, true},
		{"typed custom registry", "", "registry.example.com/images", false, false},
		{"cleared custom registry", "registry.example.com/images", "", false, true},
		{"prebuilt images", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp(t)
			app.deps.GCP.DryRun = false
			app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
			app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: snapshot.Commit})
			st := app.deps.Setup
			st.Track, st.ProjectID, st.KoDockerRepo = state.TrackAdvanced, "acme", tc.savedRegistry
			if tc.prebuilt {
				st.ImageRepo, st.ImageTag = testImageRepo, testImageTag
			}
			scr := newProjectScreen(app.deps)
			for i, f := range scr.fields {
				if f.label == "Image registry (leave empty for default)" {
					scr.fields[i].input.SetValue(tc.typedRegistry)
				}
			}
			msg := scr.submit()().(projValidMsg)
			if msg.err != nil || msg.permErr != nil || len(msg.missing) == 0 {
				t.Fatalf("permission check failed: %+v", msg)
			}
			for _, permission := range gcp.RepositoryPermissions {
				if slices.Contains(msg.missing, permission) != tc.want {
					t.Errorf("missing permissions = %v; want repository permissions = %t", msg.missing, tc.want)
				}
			}
		})
	}
}

// The doctor cannot know yet whether this install builds anything with
// docker, so a docker problem only warns there; the images step repeats it
// next to "Build from source", and installation blocks before provisioning.
func TestDoctorOnlyWarnsAboutDocker(t *testing.T) {
	result := func(status doctor.Status) func(context.Context) doctor.Result {
		return func(context.Context) doctor.Result { return doctor.Result{Status: status, Detail: "d", Fix: "fix"} }
	}
	run := func(checks []doctor.Check) (*App, *doctorScreen, tea.Cmd) {
		app := testApp(t)
		app.deps.Checks = checks
		scr := newDoctorScreen(app.deps)
		for i, c := range scr.checks {
			scr.Update(doctorResMsg{scr, i, c.Run(context.Background())})
		}
		return app, scr, scr.Update(key("enter"))
	}

	app, scr, cmd := run([]doctor.Check{
		{Key: "gcloud", Fatal: true, Run: result(doctor.Pass)},
		{Key: "docker", SourceOnly: true, Run: result(doctor.Warn)},
	})
	if cmd == nil || !app.deps.DockerWarned {
		t.Error("enter should go past a docker warning and record it")
	}
	if !strings.Contains(scr.View(100), "only needed to build Substrate 0.2 or later from source") {
		t.Error("the doctor should say who the docker warning matters to")
	}
	if !strings.Contains(newImagesScreen(app.deps).View(100), "The setup check found Docker problems") {
		t.Error("the images step should repeat the docker warning next to Build from source")
	}

	if app, _, _ := run([]doctor.Check{
		{Key: "gcloud", Fatal: true, Run: result(doctor.Pass)},
		{Key: "docker", SourceOnly: true, Run: result(doctor.Pass)},
	}); app.deps.DockerWarned {
		t.Error("passing docker checks should leave no warning")
	}
	if _, _, cmd := run([]doctor.Check{
		{Key: "gcloud", Fatal: true, Run: result(doctor.Fail)},
		{Key: "docker", SourceOnly: true, Run: result(doctor.Warn)},
	}); cmd != nil {
		t.Error("enter must not go past a check every install needs")
	}
}

// The docker checks run against the registry the install will push to, and
// only when it builds envoy-dataplane with docker at all.
func TestProjectScreenChecksDockerOnlyForAnEnvoyBuild(t *testing.T) {
	t.Setenv("ATE_ATENET_DATAPLANE", "")
	app := testApp(t)
	app.deps.DryRun = false
	app.deps.Builder = snapshot.NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	app.deps.Setup.Track = state.TrackAdvanced

	scr := newProjectScreen(app.deps)
	st := scr.inputSetup("acme")
	if got, _ := scr.dockerRegistry(&st); got != "" {
		t.Errorf("the pin builds nothing with docker, got registry %q", got)
	}
	app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: strings.Repeat("a", 40), EnvoyDataplane: true})
	scr = newProjectScreen(app.deps)
	scr.fields[1].input.SetValue("europe-west4-a")
	st = scr.inputSetup("acme")
	if got, guessed := scr.dockerRegistry(&st); got != "europe-west4-docker.pkg.dev/acme/ate-images" || !guessed {
		t.Errorf("dockerRegistry = %q, %v; want the default registry in the zone's region, guessed", got, guessed)
	}
	scr.fields[scr.repositoryField-1].input.SetValue("us-docker.pkg.dev/acme/ate")
	st = scr.inputSetup("acme")
	if got, guessed := scr.dockerRegistry(&st); got != "us-docker.pkg.dev/acme/ate" || guessed {
		t.Errorf("dockerRegistry = %q, %v; want the typed registry, not guessed", got, guessed)
	}
	if app.deps.Setup.KoDockerRepo != "" {
		t.Error("probing the registry must not commit it before the project validates")
	}
	app.deps.Setup.ImageRepo, app.deps.Setup.ImageTag = testImageRepo, testImageTag
	scr = newProjectScreen(app.deps)
	st = scr.inputSetup("acme")
	if got, _ := scr.dockerRegistry(&st); got != "" {
		t.Errorf("a pre-built install builds nothing with docker, got registry %q", got)
	}
}

// A docker problem blocks the step outright, with the fix on screen: unlike a
// missing IAM role there is no one else about to fix it.
func TestProjectScreenBlocksOnDocker(t *testing.T) {
	app := testApp(t)
	scr := newProjectScreen(app.deps)
	failed := projValidMsg{owner: scr, number: "42", docker: []failedCheck{{
		"Docker credentials for gcr.io",
		doctor.Result{Status: doctor.Fail, Detail: "no credentials", Fix: "gcloud auth configure-docker gcr.io"},
	}}}
	if cmd := scr.Update(failed); cmd != nil {
		t.Fatal("a docker failure must not advance the wizard")
	}
	if !strings.Contains(scr.errText, "gcloud auth configure-docker gcr.io") {
		t.Errorf("error should carry the fix, got %q", scr.errText)
	}
	if scr.permAcked {
		t.Error("a docker failure must not count as acknowledging a permission problem")
	}
	if cmd := scr.Update(failed); cmd != nil {
		t.Fatal("a second failure on a registry the user typed must still block")
	}
	if cmd := scr.Update(projValidMsg{owner: scr, number: "42"}); cmd == nil {
		t.Error("once docker passes, the step should advance")
	}
}

// The default registry's host is guessed from the zone field, and connecting
// an existing cluster can move it to another region. A docker failure there
// is shown once and then waved through for the same registry; provision checks
// the final host. Another registry, or any edit, shows it again.
func TestProjectScreenOnlyWarnsAboutAGuessedRegistry(t *testing.T) {
	app := testApp(t)
	scr := newProjectScreen(app.deps)
	guessed := func(registry string) projValidMsg {
		return projValidMsg{owner: scr, number: "42", dockerRegistry: registry, dockerGuessed: true, docker: []failedCheck{{
			"Docker credentials for us-west1-docker.pkg.dev",
			doctor.Result{Status: doctor.Fail, Detail: "no credentials", Fix: "gcloud auth configure-docker us-west1-docker.pkg.dev"},
		}}}
	}
	const west = "us-west1-docker.pkg.dev/acme/ate-images"
	if cmd := scr.Update(guessed(west)); cmd != nil {
		t.Fatal("the first failure on a guessed registry must stop the step")
	}
	for _, want := range []string{"gcloud auth configure-docker us-west1-docker.pkg.dev", "comes from the zone above", "Submit again to continue anyway"} {
		if !strings.Contains(scr.errText, want) {
			t.Errorf("error lacks %q: %q", want, scr.errText)
		}
	}
	if cmd := scr.Update(guessed(west)); cmd == nil {
		t.Error("a second submit with the same guessed registry should advance")
	}
	if cmd := scr.Update(guessed("europe-west4-docker.pkg.dev/acme/ate-images")); cmd != nil {
		t.Error("a different guessed registry must be shown again")
	}
	scr.Update(key("x"))
	if scr.dockerAcked != "" {
		t.Errorf("an edit should re-arm the docker warning, dockerAcked = %q", scr.dockerAcked)
	}
}

// driveProject feeds scr the messages cmd produces, and theirs in turn, until
// they drain. It reports whether the screen asked to advance.
func driveProject(t *testing.T, scr *projectScreen, cmd tea.Cmd) (advanced bool) {
	t.Helper()
	queue := runCmd(cmd)
	deadline := time.Now().Add(30 * time.Second)
	for len(queue) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("project screen did not settle")
		}
		msg := queue[0]
		queue = queue[1:]
		if msg == tea.Msg(navNext) {
			advanced = true
			continue
		}
		queue = append(queue, runCmd(scr.Update(msg))...)
	}
	return advanced
}

// enableRunner records the specs it is handed and, with fail set, fails
// `gcloud services enable` the way a missing role does (or with failLine,
// when set). Everything else it replays.
type enableRunner struct {
	inner    execx.Runner
	fail     bool
	failLine string
	argv     *[][]string
}

func (r enableRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	*r.argv = append(*r.argv, spec.Argv)
	if !r.fail || spec.Label != "enable "+gcp.GKEService {
		return r.inner.Start(ctx, spec)
	}
	line := r.failLine
	if line == "" {
		line = "ERROR: (gcloud.services.enable) PERMISSION_DENIED: Permission denied to enable service [container.googleapis.com]"
	}
	ch := make(chan execx.Event, 2)
	ch <- execx.Event{Line: line, Stderr: true}
	ch <- execx.Event{Done: true, Err: errors.New("exit status 1")}
	close(ch)
	return ch
}

// No billing blocks outright, with the fix on screen, and is not something
// [e] can fix: e keeps typing.
func TestProjectScreenBlocksOnBilling(t *testing.T) {
	app := testApp(t)
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	if cmd := scr.Update(projValidMsg{owner: scr, number: "42", billingOff: true, apiOff: true}); cmd != nil {
		t.Fatal("a project without billing must not advance the wizard")
	}
	for _, want := range []string{"gcloud billing projects link acme", "billing/linkedaccount?project=acme", gcp.GKEService} {
		if !strings.Contains(scr.errText, want) {
			t.Errorf("error should mention %q, got %q", want, scr.errText)
		}
	}
	if scr.enableFor != "" {
		t.Error("enabling the API cannot work before billing is linked, so it must not be offered")
	}
	scr.Update(key("e"))
	if got := scr.fields[0].input.Value(); got != "acmee" {
		t.Errorf("without an offer e should type, field = %q", got)
	}
	if scr.permAcked || scr.probeAcked {
		t.Error("no billing must not count as acknowledging anything")
	}
	if cmd := scr.Update(projValidMsg{owner: scr, number: "42"}); cmd == nil {
		t.Error("once billing is linked, the step should advance")
	}
}

// A project with billing but without the GKE API blocks, offers [e], and
// [e] enables it and validates again.
func TestProjectScreenEnablesTheGKEAPI(t *testing.T) {
	app := testApp(t)
	var argv [][]string
	app.deps.Runner = enableRunner{inner: execx.DryRun{Delay: time.Millisecond}, argv: &argv}
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	if cmd := scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true}); cmd != nil {
		t.Fatal("a project without the GKE API must not advance the wizard")
	}
	if scr.enableFor != "acme" || !strings.Contains(scr.errText, gcp.EnableServiceCommand("acme", gcp.GKEService)) {
		t.Fatalf("expected an offer to enable the API on acme, got enableFor=%q err=%q", scr.enableFor, scr.errText)
	}
	if hints := scr.Hints(); hints[0].Key != "e" {
		t.Errorf("hints should lead with [e], got %v", hints)
	}

	cmd := scr.Update(key("e"))
	if scr.enabling == nil || !strings.Contains(scr.View(100), "Enabling "+gcp.GKEService) {
		t.Fatalf("e should start enabling the API:\n%s", scr.View(100))
	}
	if got := scr.fields[0].input.Value(); got != "acme" {
		t.Errorf("the offer's e must not type, field = %q", got)
	}
	// The dry-run client reports a healthy project, so the check that
	// follows a successful enable passes and the step advances.
	if !driveProject(t, scr, cmd) {
		t.Fatalf("after enabling, the project should validate and advance; err=%q", scr.errText)
	}
	want := strings.Join(gcp.EnableService("acme", gcp.GKEService).Argv, " ")
	if len(argv) != 1 || strings.Join(argv[0], " ") != want {
		t.Errorf("runner got %v, want one %q", argv, want)
	}
}

// The running enable is the screen's execComp, and [v] pressed through the
// App opens the log overlay on its live output, as on every other exec
// screen. Without an enable, v is just a letter for the focused field.
func TestProjectScreenExposesTheEnableToTheLogOverlay(t *testing.T) {
	app := testApp(t)
	var argv [][]string
	app.deps.Runner = enableRunner{inner: execx.DryRun{Delay: time.Millisecond}, argv: &argv}
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	scr := newProjectScreen(app.deps)
	app.cur = scr
	var _ execCompProvider = scr
	if scr.logComp() != nil {
		t.Fatal("no enable is running yet, logComp should be nil")
	}
	scr.fields[0].input.SetValue("acme")
	app.Update(key("v"))
	if app.over == overlayLog || scr.fields[0].input.Value() != "acmev" {
		t.Fatalf("with no enable running, v should type; over=%v field=%q", app.over, scr.fields[0].input.Value())
	}
	scr.fields[0].input.SetValue("acme")

	scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true})
	queue := runCmd(scr.Update(key("e")))
	if scr.logComp() == nil || scr.logComp() != scr.enabling {
		t.Fatal("while enabling, logComp should return the running enable")
	}
	// Let the enable print something, but not finish.
	deadline := time.Now().Add(10 * time.Second)
	for len(scr.enabling.lines) == 0 {
		if len(queue) == 0 || time.Now().After(deadline) {
			t.Fatal("the enable printed nothing")
		}
		msg := queue[0]
		queue = queue[1:]
		queue = append(queue, runCmd(scr.Update(msg))...)
	}
	if scr.enabling == nil {
		t.Fatal("the enable finished before v could be pressed")
	}
	app.Update(key("v"))
	if app.over != overlayLog || !app.logFromComp {
		t.Fatalf("v during the enable should open the log on its output; over=%v fromComp=%v", app.over, app.logFromComp)
	}
	if got := scr.fields[0].input.Value(); got != "acme" {
		t.Errorf("v must not reach the field during the enable, got %q", got)
	}
	app.Update(key("v")) // close the overlay
	driveProject(t, scr, cmdOf(queue))
	if scr.logComp() != nil {
		t.Error("once the enable is over, logComp should be nil again")
	}
}

// cmdOf replays already-produced messages as a command.
func cmdOf(msgs []tea.Msg) tea.Cmd {
	cmds := make([]tea.Cmd, len(msgs))
	for i, m := range msgs {
		m := m
		cmds[i] = func() tea.Msg { return m }
	}
	return tea.Batch(cmds...)
}

// A failed enable says why and how to fix it, and offers [e] again.
func TestProjectScreenEnableFailureOffersRetry(t *testing.T) {
	app := testApp(t)
	var argv [][]string
	app.deps.Runner = enableRunner{inner: execx.DryRun{Delay: time.Millisecond}, fail: true, argv: &argv}
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true})

	if driveProject(t, scr, scr.Update(key("e"))) {
		t.Fatal("a failed enable must not advance the wizard")
	}
	if scr.enabling != nil {
		t.Error("the enable should be over")
	}
	for _, want := range []string{"PERMISSION_DENIED", "roles/serviceusage.serviceUsageAdmin", "[e] to try again"} {
		if !strings.Contains(scr.errText, want) {
			t.Errorf("error should mention %q, got %q", want, scr.errText)
		}
	}
	if scr.enableFor != "acme" {
		t.Error("a failed enable should stay retryable with [e]")
	}
}

// A failed enable asks the billing API why before picking a panel:
//   - billing provably off: the billing panel, [e] withdrawn
//   - billing provably on: gcloud's text decides permission vs. other, and
//     a "billing" in it is not believed
//   - billing probe cannot answer: gcloud's text is the fallback, billing
//     included
//
// Status names count, never bare codes: an id containing 403 is "other".
func TestProjectScreenEnableFailureHintFollowsTheCause(t *testing.T) {
	const (
		billingLine = "ERROR: (gcloud.services.enable) FAILED_PRECONDITION: Billing must be enabled for activation of service(s) 'container.googleapis.com' to proceed."
		permLine    = "ERROR: (gcloud.services.enable) PERMISSION_DENIED: Permission denied to enable service [container.googleapis.com]"
		// gcloud's PERMISSION_DENIED variants can name billing too.
		permBillLine = "ERROR: (gcloud.services.enable) PERMISSION_DENIED: Permission denied to enable service [container.googleapis.com]; caller lacks serviceusage.services.enable, which is checked before billing."
		otherLine    = "ERROR: (gcloud.services.enable) UNAVAILABLE: The service is currently unavailable."
		id403Line    = "ERROR: (gcloud.services.enable) INTERNAL: Operation operations/acf.p2-403712345678-5d1e failed."
	)
	type probe struct {
		on  bool
		err error
	}
	var (
		billingOn  = probe{on: true}
		billingOff = probe{on: false}
		cannotTell = probe{err: errors.New("403 Forbidden: PERMISSION_DENIED on billingInfo")}
	)
	// Panels, recognized by what only they say.
	const (
		billingPanel = "Billing is not enabled on acme"
		enableBill   = "Billing must be enabled on acme"
		permPanel    = "roles/serviceusage.serviceUsageAdmin"
		retry        = "[e] to try again"
	)
	for _, tc := range []struct {
		name       string
		probe      probe
		line       string
		want, not  []string
		keepsOffer bool
	}{
		{"off/billing text", billingOff, billingLine, []string{billingPanel, "gcloud billing projects link acme"}, []string{permPanel, retry}, false},
		{"off/permission text", billingOff, permLine, []string{billingPanel}, []string{permPanel, retry}, false},
		{"off/other text", billingOff, otherLine, []string{billingPanel}, []string{permPanel, retry}, false},

		{"on/billing text", billingOn, billingLine, []string{"FAILED_PRECONDITION", retry}, []string{billingPanel, enableBill, permPanel}, true},
		{"on/permission text", billingOn, permLine, []string{"PERMISSION_DENIED", permPanel, retry}, []string{billingPanel, enableBill}, true},
		// Billing is confirmed on, so a permission line that mentions
		// billing is a permission failure, not a billing one.
		{"on/permission text naming billing", billingOn, permBillLine, []string{"PERMISSION_DENIED", permPanel, retry}, []string{billingPanel, enableBill}, true},
		{"on/other text", billingOn, otherLine, []string{"UNAVAILABLE", gcp.EnableServiceCommand("acme", gcp.GKEService), retry}, []string{permPanel, enableBill}, true},
		{"on/403 in an id", billingOn, id403Line, []string{"INTERNAL", retry}, []string{permPanel, enableBill}, true},

		{"unknown/billing text", cannotTell, billingLine, []string{"FAILED_PRECONDITION", enableBill, "billing/linkedaccount?project=acme"}, []string{permPanel, retry}, false},
		{"unknown/permission text", cannotTell, permLine, []string{permPanel, retry}, []string{enableBill}, true},
		{"unknown/other text", cannotTell, otherLine, []string{"UNAVAILABLE", retry}, []string{permPanel, enableBill}, true},
	} {
		app := testApp(t)
		var argv [][]string
		app.deps.Runner = enableRunner{inner: execx.DryRun{Delay: time.Millisecond}, fail: true, failLine: tc.line, argv: &argv}
		scr := newProjectScreen(app.deps)
		var asked []string
		scr.billingCheck = func(_ context.Context, pid string) (bool, error) {
			asked = append(asked, pid)
			return tc.probe.on, tc.probe.err
		}
		scr.fields[0].input.SetValue("acme")
		scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true})
		if driveProject(t, scr, scr.Update(key("e"))) {
			t.Fatalf("%s: a failed enable must not advance the wizard", tc.name)
		}
		if len(asked) != 1 || asked[0] != "acme" {
			t.Errorf("%s: billing should be asked once about acme, asked %v", tc.name, asked)
		}
		if scr.validating || scr.checkingEnable {
			t.Errorf("%s: the check should be over", tc.name)
		}
		for _, w := range tc.want {
			if !strings.Contains(scr.errText, w) {
				t.Errorf("%s: error should mention %q, got %q", tc.name, w, scr.errText)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(scr.errText, n) {
				t.Errorf("%s: error should not mention %q, got %q", tc.name, n, scr.errText)
			}
		}
		// A billing failure cannot be retried away, so it withdraws [e]:
		// the hints drop it and e types again. Anything else keeps it.
		if offered := scr.enableFor != ""; offered != tc.keepsOffer {
			t.Errorf("%s: enableFor = %q, want offer kept = %v", tc.name, scr.enableFor, tc.keepsOffer)
		}
		if hints := scr.Hints(); (hints[0].Key == "e") != tc.keepsOffer {
			t.Errorf("%s: hints = %v", tc.name, hints)
		}
		if !tc.keepsOffer {
			before := len(argv)
			scr.Update(key("e"))
			if scr.enabling != nil || len(argv) != before || scr.fields[0].input.Value() != "acmee" {
				t.Errorf("%s: e should type, not re-run the enable; field=%q", tc.name, scr.fields[0].input.Value())
			}
		}
	}
}

// The hint bar only advertises keys that do something: during the billing
// check that is esc alone (not the [e]/[enter] of the offer still standing
// behind it), and while the project validates, nothing.
func TestProjectScreenHintsDuringChecks(t *testing.T) {
	app := testApp(t)
	scr, check, ctxs := startHungCheck(t, app, "ERROR: (gcloud.services.enable) UNAVAILABLE: try again")
	go check()
	<-ctxs
	if hints := scr.Hints(); len(hints) != 1 || hints[0] != (Hint{"esc", "stop waiting"}) {
		t.Errorf("during the billing check hints = %v, want only [esc] stop waiting", hints)
	}
	scr.abandonCheck()

	scr.submit()
	if hints := scr.Hints(); len(hints) != 1 || hints[0] != (Hint{"esc", "stop waiting"}) {
		t.Errorf("while validating hints = %v, want only [esc] stop waiting", hints)
	}
	scr.Stop()
}

// A submit's checks are bounded as a whole and can be abandoned, like the
// billing check: with the network down every gcloud call would otherwise
// wait its own timeout in turn while every key is swallowed. esc stops
// waiting at once (a second esc goes back), v / ? reach the app meanwhile,
// and the abandoned submit's late result must not advance the wizard.
func TestProjectScreenSubmitIsBoundedAndCancellable(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	scr := newProjectScreen(app.deps)
	app.cur = scr
	ctxs := make(chan context.Context, 1)
	scr.projectNumber = func(ctx context.Context, _ string) (string, error) {
		ctxs <- ctx
		<-ctx.Done()
		// A healthy answer that would advance the wizard if this late
		// result were not dropped.
		return "42", nil
	}
	scr.fields[0].input.SetValue("acme")
	cmd := scr.submit()
	if scr.CapturesText() {
		t.Error("while validating the app's keys must get through")
	}
	if hints := scr.Hints(); len(hints) != 1 || hints[0].Key != "esc" {
		t.Errorf("while validating hints = %v, want only [esc]", hints)
	}

	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	ctx := <-ctxs
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > submitTimeout {
		t.Errorf("the submit must be bounded by %v, deadline set=%v", submitTimeout, ok)
	}

	app.Update(key("v"))
	if app.over != overlayLog {
		t.Error("v while validating should open the log overlay")
	}
	app.Update(key("v")) // close it

	start := time.Now()
	app.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if time.Since(start) > 100*time.Millisecond {
		t.Errorf("esc took %v; it must not wait for the checks", time.Since(start))
	}
	if scr.validating || !strings.Contains(scr.errText, "Stopped validating acme") {
		t.Fatalf("esc should stop validating at once; validating=%v err=%q", scr.validating, scr.errText)
	}
	if ctx.Err() == nil {
		t.Error("esc should cancel the submit's context")
	}
	if !scr.CapturesText() {
		t.Error("after esc the fields should take input again")
	}

	select {
	case late := <-done:
		if cmd := scr.Update(late); cmd != nil {
			t.Error("an abandoned submit's late result must not advance the wizard")
		}
		if !strings.Contains(scr.errText, "Stopped validating acme") {
			t.Errorf("a late result replaced the panel: %q", scr.errText)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled submit did not return")
	}

	// A second esc goes back, as on the plain screen.
	if cmd := scr.Update(tea.KeyMsg{Type: tea.KeyEsc}); cmd == nil {
		t.Error("esc with nothing running should go back")
	}
}

// A check cut off by the submit's own deadline says so, whichever check it
// was: the project lookup names its step, and the probe and IAM errors,
// whose panels already name theirs, just gain the time. An error from a
// live context, or no error, is passed through unchanged.
func TestDeadlineHitWordsSubmitTimeouts(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	probe := errors.New(`reading billing info for acme: Get "https://cloudbilling.googleapis.com/…": context deadline exceeded`)

	if got := deadlineHit(expired, probe, ""); !strings.HasPrefix(got.Error(), "timed out after 30s: reading billing info") || !errors.Is(got, probe) {
		t.Errorf("probe error at the deadline = %q, want it prefixed with the submit timeout and still wrapping the original", got)
	}
	if got := deadlineHit(expired, probe, "looking up project acme"); !strings.HasPrefix(got.Error(), "timed out after 30s looking up project acme: ") {
		t.Errorf("lookup error at the deadline = %q, want it to name the step", got)
	}
	if got := deadlineHit(context.Background(), probe, ""); got != probe {
		t.Errorf("an error from a live context should pass through unchanged, got %q", got)
	}
	if got := deadlineHit(expired, nil, ""); got != nil {
		t.Errorf("no error should stay no error, got %v", got)
	}
}

// On a track that builds with docker, the docker checks must not run once
// the submit's deadline has passed: on the dead context every one of them
// fails at once ("daemon is not running"), and Update shows that docker
// panel ahead of probeErr/permErr, hiding the "timed out" that is the real
// story. Here the lookup returns only as the deadline fires, so everything
// after it would run on the expired context.
func TestProjectScreenSkipsDockerChecksAfterTheDeadline(t *testing.T) {
	t.Setenv("ATE_ATENET_DATAPLANE", "")
	defer func(d time.Duration) { submitTimeout = d }(submitTimeout)
	submitTimeout = 20 * time.Millisecond

	app := testApp(t)
	app.deps.DryRun = false
	app.deps.Builder = snapshot.NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	app.deps.Setup.Track = state.TrackAdvanced
	app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: strings.Repeat("a", 40), EnvoyDataplane: true})
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	scr.fields[scr.repositoryField-1].input.SetValue("us-docker.pkg.dev/acme/ate")
	st := scr.inputSetup("acme")
	if registry, _ := scr.dockerRegistry(&st); registry == "" {
		t.Fatal("setup: this install should build with docker")
	}
	scr.projectNumber = func(ctx context.Context, _ string) (string, error) {
		<-ctx.Done()
		return "42", nil
	}

	msg, ok := scr.submit()().(projValidMsg)
	if !ok {
		t.Fatal("submit should produce a projValidMsg")
	}
	if len(msg.docker) != 0 {
		t.Errorf("docker checks ran on the expired context and reported %d bogus failures, first: %+v", len(msg.docker), msg.docker[0])
	}
}

// startHungCheck drives a failing enable up to the billing check, whose
// billingCheck blocks until its context ends, and returns the check's
// command unrun along with the context the check was handed.
func startHungCheck(t *testing.T, app *App, failLine string) (*projectScreen, tea.Cmd, <-chan context.Context) {
	t.Helper()
	var argv [][]string
	app.deps.Runner = enableRunner{inner: execx.DryRun{Delay: time.Millisecond}, fail: true, failLine: failLine, argv: &argv}
	scr := newProjectScreen(app.deps)
	app.cur = scr
	ctxs := make(chan context.Context, 1)
	scr.billingCheck = func(ctx context.Context, _ string) (bool, error) {
		ctxs <- ctx
		<-ctx.Done()
		// A definite "billing off", which would replace the panel if a
		// late answer were not dropped.
		return false, nil
	}
	scr.fields[0].input.SetValue("acme")
	scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true})
	queue := runCmd(scr.Update(key("e")))
	deadline := time.Now().Add(10 * time.Second)
	for !scr.checkingEnable {
		if len(queue) == 0 || time.Now().After(deadline) {
			t.Fatal("the failed enable never started the billing check")
		}
		msg := queue[0]
		queue = queue[1:]
		cmd := scr.Update(msg)
		if scr.checkingEnable {
			return scr, cmd, ctxs
		}
		queue = append(queue, runCmd(cmd)...)
	}
	t.Fatal("unreachable")
	return nil, nil, nil
}

// The billing check after a failed enable is bounded and can be abandoned:
// the enable often failed because the network is down, and before the
// check its panel appeared at once. esc shows the failure from gcloud's
// text straight away and drops the check's late answer; meanwhile v, / and
// ? reach the app as during the enable.
func TestProjectScreenBillingCheckIsBoundedAndCancellable(t *testing.T) {
	const permLine = "ERROR: (gcloud.services.enable) PERMISSION_DENIED: Permission denied to enable service [container.googleapis.com]"
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	scr, check, ctxs := startHungCheck(t, app, permLine)
	if scr.CapturesText() {
		t.Error("during the check the app's keys must get through")
	}

	done := make(chan tea.Msg, 1)
	go func() { done <- check() }()
	ctx := <-ctxs
	dl, ok := ctx.Deadline()
	if !ok || time.Until(dl) > enableCheckTimeout {
		t.Errorf("the check must be bounded by %v, deadline set=%v in %v", enableCheckTimeout, ok, time.Until(dl))
	}

	app.Update(key("v"))
	if app.over != overlayLog {
		t.Error("v during the check should open the log overlay")
	}
	app.Update(key("v")) // close it

	start := time.Now()
	app.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if time.Since(start) > 100*time.Millisecond {
		t.Errorf("esc took %v; it must not wait for the check", time.Since(start))
	}
	if scr.checkingEnable || scr.validating {
		t.Fatal("esc should end the check")
	}
	if !strings.Contains(scr.errText, "roles/serviceusage.serviceUsageAdmin") || scr.enableFor != "acme" {
		t.Errorf("esc should show the failure from gcloud's text (permission, [e] kept); err=%q enableFor=%q", scr.errText, scr.enableFor)
	}
	if ctx.Err() == nil {
		t.Error("esc should cancel the check's context")
	}

	// The abandoned check's answer ("billing off") arrives late and must
	// not replace the panel.
	select {
	case late := <-done:
		shown := scr.errText
		scr.Update(late)
		if scr.errText != shown {
			t.Errorf("a late check result replaced the panel: %q", scr.errText)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled check did not return")
	}
}

// The offer is for the project as validated: editing the fields withdraws
// it, and e types again.
func TestProjectScreenEditWithdrawsTheEnableOffer(t *testing.T) {
	app := testApp(t)
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true})
	scr.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if scr.enableFor != "" {
		t.Fatal("editing the project should withdraw the offer")
	}
	scr.Update(key("e"))
	if got := scr.fields[0].input.Value(); got != "acme" {
		t.Errorf("field = %q, want the backspaced-then-typed %q", got, "acme")
	}
	if scr.enabling != nil {
		t.Error("e must not enable once the offer is withdrawn")
	}
}

// Moving to another field withdraws the offer too: an e typed into the zone
// or machine type must land there, not start the enable.
func TestProjectScreenFocusChangeWithdrawsTheEnableOffer(t *testing.T) {
	for _, move := range []string{"tab", "down", "shift+tab", "up"} {
		app := testApp(t)
		var argv [][]string
		app.deps.Runner = enableRunner{inner: execx.DryRun{Delay: time.Millisecond}, argv: &argv}
		scr := newProjectScreen(app.deps)
		scr.fields[0].input.SetValue("acme")
		scr.Update(projValidMsg{owner: scr, number: "42", apiOff: true})
		var msg tea.KeyMsg
		switch move {
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		case "down":
			msg = tea.KeyMsg{Type: tea.KeyDown}
		case "shift+tab":
			msg = tea.KeyMsg{Type: tea.KeyShiftTab}
		case "up":
			msg = tea.KeyMsg{Type: tea.KeyUp}
		}
		scr.Update(msg)
		if scr.enableFor != "" {
			t.Errorf("%s: moving focus should withdraw the offer", move)
		}
		before := scr.fields[scr.focus].input.Value()
		scr.Update(key("e"))
		if scr.enabling != nil || len(argv) != 0 {
			t.Errorf("%s: e must not enable after a focus change", move)
		}
		if got := scr.fields[scr.focus].input.Value(); got != before+"e" {
			t.Errorf("%s: e should type into the focused field, got %q", move, got)
		}
	}
}

// A billing or API probe that could not run proves nothing: it is shown
// once, and the next enter goes on, as a failed permission probe does.
func TestProjectScreenProbeErrorIsAdvisory(t *testing.T) {
	app := testApp(t)
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	failed := projValidMsg{owner: scr, number: "42", probeErr: errors.New("403 Forbidden: Cloud Billing API has not been used")}
	if cmd := scr.Update(failed); cmd != nil {
		t.Fatal("the first probe error should be shown, not skipped")
	}
	if !strings.Contains(scr.errText, "Could not verify billing") || !strings.Contains(scr.errText, "has not been used") {
		t.Errorf("error should explain what could not be checked, got %q", scr.errText)
	}
	if cmd := scr.Update(failed); cmd == nil {
		t.Error("once shown, a probe error should not block the next enter")
	}
}

// An ack is for the project it was given on. Ack a probe failure (and a
// permission failure) on one project, change the field, and the next
// project's failures are shown again rather than waved through.
func TestProjectScreenEditResetsTheAcks(t *testing.T) {
	app := testApp(t)
	scr := newProjectScreen(app.deps)
	scr.fields[0].input.SetValue("acme")
	probeFail := projValidMsg{owner: scr, number: "42", probeErr: errors.New("403 Forbidden")}
	permFail := projValidMsg{owner: scr, number: "42", missing: gcp.BootstrapPermissions[:1]}
	scr.Update(probeFail)
	scr.Update(permFail)
	if !scr.probeAcked || !scr.permAcked {
		t.Fatalf("both problems should be acknowledged on acme, probe=%v perm=%v", scr.probeAcked, scr.permAcked)
	}

	for _, r := range "-b" {
		scr.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if scr.probeAcked || scr.permAcked {
		t.Fatal("editing the project should reset both acks")
	}
	if cmd := scr.Update(probeFail); cmd != nil {
		t.Error("acme-b's probe error must be shown, not swallowed by acme's ack")
	}
	if !strings.Contains(scr.errText, "acme-b") {
		t.Errorf("the warning should be about acme-b, got %q", scr.errText)
	}
	if cmd := scr.Update(permFail); cmd != nil {
		t.Error("acme-b's missing permissions must be shown, not swallowed by acme's ack")
	}
}

// Building from source points the whole run at the commit the user chose: the
// checkout the steps fetch, and the doctor that reports on it.
func TestImagesScreenBuildFromSourceRepointsTheBuilder(t *testing.T) {
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), false)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})

	pump(t, app, key("enter")) // welcome → doctor
	pump(t, app, key("enter")) // doctor → images
	pump(t, app, key("2"))     // build from source
	pump(t, app, key("enter"))
	// The repository is not a field: only the revision in it is asked.
	scr := app.cur.(*imagesScreen)
	if len(scr.fields) != 1 || !strings.Contains(app.View(), snapshot.RepoURL) {
		t.Fatalf("source mode should ask for a revision of %s only, got %d fields:\n%s", snapshot.RepoURL, len(scr.fields), app.View())
	}
	pump(t, app, key("enter")) // submit

	if app.mach.Current() != state.Project {
		t.Fatalf("after images: %v", app.mach.Current())
	}
	if app.deps.Setup.Prebuilt() {
		t.Error("building from source must not record an image repo")
	}
	if len(app.deps.Checks) == 0 {
		t.Error("the doctor checks were not recomputed for the chosen tree")
	}
}

// A team installing its own published build types its registry here rather
// than building from source.
func TestImagesScreenAcceptsAnOverriddenRegistry(t *testing.T) {
	const registry = "us-west1-docker.pkg.dev/acme/substrate"
	const tag = "40ca1ce6"

	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	pump(t, app, key("enter")) // welcome → doctor
	pump(t, app, key("enter")) // doctor → images
	pump(t, app, key("enter")) // pre-built images

	typeOver := func(text string) {
		scr := app.cur.(*imagesScreen)
		scr.fields[scr.focus].SetValue("")
		for _, r := range text {
			pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	typeOver(registry)
	pump(t, app, key("enter")) // registry → tag
	typeOver(tag)
	pump(t, app, key("enter")) // tag → commit
	pump(t, app, key("enter")) // submit, keeping the offered commit

	if app.mach.Current() != state.Project {
		t.Fatalf("after images: %v", app.mach.Current())
	}
	st := app.deps.Setup
	if st.ImageRepo != registry || st.ImageTag != tag {
		t.Fatalf("images = %s:%s, want %s:%s", st.ImageRepo, st.ImageTag, registry, tag)
	}
	// Still a pre-built install: someone else's registry is no more pushed to
	// than the release one.
	if err := st.ApplyProjectDefaults(); err != nil {
		t.Fatal(err)
	}
	if st.KoDockerRepo != "" {
		t.Errorf("KoDockerRepo = %q, want empty for a pre-built install", st.KoDockerRepo)
	}
}

// A tag outside the image tag grammar has to be caught at the prompt, not once
// the cluster has already been bootstrapped.
func TestImagesScreenRejectsAMalformedTag(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	pump(t, app, key("enter")) // welcome → doctor
	pump(t, app, key("enter")) // doctor → images
	pump(t, app, key("enter")) // pre-built images
	clearField(t, app)
	typeText(t, app, testImageRepo)
	pump(t, app, key("enter")) // registry → tag

	scr := app.cur.(*imagesScreen)
	scr.fields[scr.focus].SetValue("")
	for _, r := range "my/team:v1" {
		pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	pump(t, app, key("enter")) // tag → commit
	pump(t, app, key("enter")) // submit

	if app.mach.Current() != state.Images {
		t.Fatalf("a malformed tag must not advance: %v", app.mach.Current())
	}
	if scr.errText == "" {
		t.Error("no error was shown for the rejected tag")
	}
	if scr.focus != 1 {
		t.Errorf("focus = %d, want the tag field", scr.focus)
	}
}

// ate-setup reads the manifests from a checkout, so pre-built images come with
// the commit to read them from: no registry has a commit published alongside
// it, and the user says which one its images match. Moving that commit moves
// the tree without turning the install into a build.
func TestImagesScreenTakesAManifestRevisionWithPrebuiltImages(t *testing.T) {
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	pump(t, app, key("enter")) // welcome → doctor
	pump(t, app, key("enter")) // doctor → images
	pump(t, app, key("enter")) // pre-built images
	clearField(t, app)
	typeText(t, app, testImageRepo)
	pump(t, app, key("enter")) // registry → tag
	clearField(t, app)
	typeText(t, app, testImageTag)
	pump(t, app, key("enter")) // tag → commit

	scr := app.cur.(*imagesScreen)
	scr.fields[scr.focus].SetValue("")
	for _, r := range "release-0.1" {
		pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	pump(t, app, key("enter")) // submit; the dry-run resolver answers with the pin

	if app.mach.Current() != state.Project {
		t.Fatalf("after images: %v", app.mach.Current())
	}
	if !app.deps.Setup.Prebuilt() {
		t.Error("naming a manifest revision must not turn this into a build")
	}
	if len(app.deps.Checks) == 0 {
		t.Error("the doctor checks were not recomputed for the chosen tree")
	}
}

// typeText enters text into the focused field as one pasted key message; see
// typeReleaseImages for why not a message per character.
func typeText(t *testing.T, app *App, text string) {
	t.Helper()
	pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text), Paste: true})
}

// TestDryRunUpgradeEndToEnd walks the upgrade track: welcome (upgrade) →
// doctor → the cluster named and its API server read → images (the release)
// → fetch, then set up ~/ate-upgrade on request (dry-run) → complete. The new
// version is the release the images step offers.
func TestDryRunUpgradeEndToEnd(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}

	press("3", "enter") // upgrade track
	if app.mach.Current() != state.CheckSetup || !app.deps.Setup.Upgrade {
		t.Fatalf("after welcome: %v upgrade=%v", app.mach.Current(), app.deps.Setup.Upgrade)
	}
	press("enter") // doctor → installed cluster
	if app.mach.Current() != state.UpgradeSource {
		t.Fatalf("after doctor: %v", app.mach.Current())
	}
	typeText(t, app, "acme")
	press("enter", "enter", "enter") // cluster and location keep their defaults; the API server is read
	if app.mach.Current() != state.Images {
		scr := app.cur.(*upgradeSourceScreen)
		t.Fatalf("after the installed cluster: %v mode=%s err=%q", app.mach.Current(), scr.mode, scr.errText)
	}
	st := app.deps.Setup
	if st.ProjectID != "acme" || st.InstalledCommit != snapshot.Commit || st.InstalledVersion != "substrate-"+snapshot.ShortCommit() {
		t.Fatalf("installed cluster not read off the cluster: %+v", st)
	}

	press("enter") // pre-built images, a registry and tag, the offered commit
	typeReleaseImages(t, app)
	if app.mach.Current() != state.UpgradePlan {
		t.Fatalf("after images: %v", app.mach.Current())
	}
	if !st.Prebuilt() || st.ImageTag != testImageTag {
		t.Fatalf("images step did not record the release: %+v", st)
	}
	plan := app.cur.(*upgradePlanScreen)
	runbook := app.deps.Builder.RunbookURL()
	if !plan.fetch.ok() {
		t.Fatalf("dry-run fetch did not finish: failed=%v blocked=%q", plan.fetch.failed, plan.blocked)
	}
	if view := app.View(); !strings.Contains(view, "Press [enter] to set up ~/ate-upgrade") || strings.Contains(view, runbook) {
		t.Errorf("after the fetch, the plan should offer the set-up and no hand-over yet:\n%s", view)
	}
	press("enter") // set up ~/ate-upgrade
	if plan.prepare == nil || !plan.prepare.ok() {
		t.Fatalf("dry-run set-up did not finish: %+v", plan.prepare)
	}
	if view := app.View(); !strings.Contains(view, runbook) || !strings.Contains(view, "export NEW_RELEASE="+testImageTag) {
		t.Errorf("plan view lacks the hand-over:\n%s", view)
	}
	press("enter")
	if app.mach.Current() != state.Complete || !app.Completed {
		t.Fatalf("after plan: %v completed=%v", app.mach.Current(), app.Completed)
	}
	if view := app.View(); !strings.Contains(view, "UPGRADE PREPARED") || !strings.Contains(view, testImageTag) {
		t.Errorf("final view:\n%s", view)
	}
}

// noRecordRunner fails the cluster read and replays everything else,
// standing in for a cluster the installer cannot reach or read.
type noRecordRunner struct{ inner execx.Runner }

func (r noRecordRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label != "read the installed Substrate" {
		return r.inner.Start(ctx, spec)
	}
	ch := make(chan execx.Event, 1)
	ch <- execx.Event{Done: true, Err: errors.New("error: no atelet daemonset")}
	close(ch)
	return ch
}

// Outside --dry-run the form names no cluster until one is typed: the
// install track's defaults are examples, shown as placeholders, since shown
// as values they were submitted as a cluster nobody has.
func TestUpgradeSourceFormStartsEmptyOutsideDryRun(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter") // upgrade track; the doctor's checks run simulated
	app.deps.DryRun = false
	press("enter") // doctor → installed cluster
	scr, ok := app.cur.(*upgradeSourceScreen)
	if !ok || scr.mode != "target" {
		t.Fatalf("after doctor: %v %T", app.mach.Current(), app.cur)
	}
	for i, want := range []string{"my-project", "substrate-test", "us-west1-c"} {
		if v, p := scr.fields[i].Value(), scr.fields[i].Placeholder; v != "" || p != want {
			t.Errorf("field %d = %q with placeholder %q, want empty with placeholder %q", i, v, p, want)
		}
	}
	if view := app.View(); !strings.Contains(view, "my-project") {
		t.Errorf("the placeholder should show:\n%s", view)
	}
	press("enter", "enter", "enter")
	if app.mach.Current() != state.UpgradeSource || scr.mode != "target" || scr.focus != 0 || scr.errText != "A project ID is required." {
		t.Fatalf("an empty form should be refused: %v mode=%s focus=%d err=%q", app.mach.Current(), scr.mode, scr.focus, scr.errText)
	}
	typeText(t, app, "acme")
	press("enter")
	typeText(t, app, "prod")
	press("enter")
	typeText(t, app, "us-east1-b")
	press("enter")
	if app.mach.Current() != state.Images {
		t.Fatalf("after the cluster is typed: %v mode=%s err=%q", app.mach.Current(), scr.mode, scr.errText)
	}
	if st := app.deps.Setup; st.ProjectID != "acme" || st.ClusterName != "prod" || st.Zone != "us-east1-b" {
		t.Fatalf("the typed cluster was not recorded: %+v", st)
	}
}

// With records of the installs this machine made, the screen offers them
// newest first; a pick fills the form, and the row past them types a
// different cluster, from empty fields.
func TestUpgradeSourceOffersThisMachinesInstalls(t *testing.T) {
	records := t.TempDir()
	t.Setenv("ATE_RECORD_DIR", records)
	// Named so the older sorts first by file name.
	writeInstallRecord(t, records, "acme", "us-west1-c", "alpha", "v1.0.0", "2026-10-01T10:00:00Z")
	writeInstallRecord(t, records, "acme", "us-east4-a", "zeta", "v1.1.0", "2026-11-01T10:00:00Z")
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter")
	app.deps.DryRun = false
	press("enter")
	scr, ok := app.cur.(*upgradeSourceScreen)
	if !ok || scr.mode != "records" || len(scr.installs) != 2 || scr.installs[0].ClusterName != "zeta" {
		t.Fatalf("after doctor: %v %T mode=%s installs=%+v", app.mach.Current(), app.cur, scr.mode, scr.installs)
	}
	view := app.View()
	if zi, ai := strings.Index(view, "zeta"), strings.Index(view, "alpha"); zi < 0 || ai < 0 || zi > ai || !strings.Contains(view, "[3] Type a different cluster") {
		t.Fatalf("the records should be listed newest first, then the row to type one:\n%s", view)
	}
	// The version a record names is whatever the last deploy wrote, so a
	// row does not show it; the real one is read off the cluster after the pick.
	if strings.Contains(view, "v1.1.0") || strings.Contains(view, "v1.0.0") {
		t.Fatalf("a record's row should not show the version it names:\n%s", view)
	}

	press("3", "enter") // type a different cluster
	if scr.mode != "target" || scr.value(0) != "" || scr.value(1) != "" || scr.value(2) != "" {
		t.Fatalf("typing a different cluster should start empty: mode=%s %q %q %q", scr.mode, scr.value(0), scr.value(1), scr.value(2))
	}
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc})
	if scr.mode != "records" || scr.cursor != 0 {
		t.Fatalf("esc from the form should return to the records: mode=%s cursor=%d", scr.mode, scr.cursor)
	}

	pump(t, app, tea.KeyMsg{Type: tea.KeyDown})
	pump(t, app, tea.KeyMsg{Type: tea.KeyUp})
	press("enter") // the newest
	if scr.mode != "target" || scr.value(0) != "acme" || scr.value(1) != "zeta" || scr.value(2) != "us-east4-a" || scr.focus != 2 {
		t.Fatalf("picking a record should fill the form: mode=%s %q %q %q focus=%d", scr.mode, scr.value(0), scr.value(1), scr.value(2), scr.focus)
	}
	if view := app.View(); !strings.Contains(view, "record of zeta") {
		t.Errorf("the form should say where its values came from:\n%s", view)
	}
	press("enter") // read it
	if app.mach.Current() != state.Images {
		t.Fatalf("after the pick: %v mode=%s err=%q", app.mach.Current(), scr.mode, scr.errText)
	}
	if st := app.deps.Setup; st.ProjectID != "acme" || st.ClusterName != "zeta" || st.Zone != "us-east4-a" {
		t.Fatalf("the picked cluster was not recorded: %+v", st)
	}
}

// writeInstallRecord writes a record like ate-setup's of an install, under
// the records directory.
func writeInstallRecord(t *testing.T, records, project, location, cluster, version, writtenAt string) {
	t.Helper()
	dir := filepath.Join(records, "installs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("apiVersion: install.ate.dev/v1alpha1\ncluster:\n  context: gke_%[1]s_%[2]s_%[3]s\n  outcome: succeeded\n  substrateVersion: %[4]s\n  writtenAt: %[5]q\ngcp:\n  clusterLocation: %[2]s\n  clusterName: %[3]s\n  projectID: %[1]s\nkind: SubstrateInstall\n",
		project, location, cluster, version, writtenAt)
	if err := os.WriteFile(filepath.Join(dir, "gke_"+project+"_"+location+"_"+cluster+".yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A cluster that cannot be read can still be upgraded: the installed commit
// and version are typed in instead.
func TestUpgradeTrackFallsBackToDescribingTheCluster(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.Runner = noRecordRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter", "enter") // upgrade, doctor
	typeText(t, app, "acme")
	press("enter", "enter", "enter") // read fails
	scr := app.cur.(*upgradeSourceScreen)
	if scr.mode != "reading" || scr.comp.failed == nil {
		t.Fatalf("expected the read to fail: mode=%s failed=%v", scr.mode, scr.comp.failed)
	}
	press("m")
	if scr.mode != "manual" {
		t.Fatalf("m should describe by hand, mode=%s", scr.mode)
	}
	typeText(t, app, "0123456")
	press("enter", "enter")
	if app.mach.Current() != state.UpgradeSource || scr.focus != 0 || !strings.Contains(scr.errText, "40-character") {
		t.Fatalf("a short commit was accepted: %v focus=%d error=%q", app.mach.Current(), scr.focus, scr.errText)
	}
	const installed = "0123456789abcdef0123456789abcdef01234567"
	scr.fields[0].SetValue(installed)
	press("enter")
	typeText(t, app, "substrate-0123456789ab")
	press("enter")
	if app.mach.Current() != state.Images {
		t.Fatalf("after describing the cluster: %v (%s)", app.mach.Current(), scr.errText)
	}
	st := app.deps.Setup
	if st.InstalledCommit != installed || st.InstalledVersion != "substrate-0123456789ab" {
		t.Fatalf("described cluster not recorded: %+v", st)
	}
}

// unreportedBuildRunner replays the dry-run read with an API server that
// cannot say what it was built from, as a binary not built by ko.
type unreportedBuildRunner struct{ inner execx.Runner }

func (r unreportedBuildRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label == "read the installed Substrate" {
		spec.SimLines = []string{"SUBSTRATE_GKE_BUILD "}
	}
	return r.inner.Start(ctx, spec)
}

// An API server that does not report its build sends the track to the form,
// with a note saying why.
func TestUpgradeTrackAsksWhenTheAPIServerCannotSay(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.Runner = unreportedBuildRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter", "enter")
	typeText(t, app, "acme")
	press("enter", "enter", "enter")
	scr := app.cur.(*upgradeSourceScreen)
	if scr.mode != "manual" || !strings.Contains(scr.note, "did not report") {
		t.Fatalf("the form should ask: mode=%s note=%q", scr.mode, scr.note)
	}
	if scr.value(0) != "" || scr.value(1) != "" {
		t.Errorf("the form should start empty, got %q / %q", scr.value(0), scr.value(1))
	}
}

// The plan refuses what the runbook does not support: upgrading a version
// onto itself, and moving between pre-built images and a build from source,
// which the record decides. Back from the refusal is the images step.
func TestUpgradeTrackRefusesAnUnsupportedUpgrade(t *testing.T) {
	records := t.TempDir()
	t.Setenv("ATE_RECORD_DIR", records)
	walk := func(t *testing.T, version string) *App {
		t.Helper()
		app := testApp(t)
		app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
		app.deps.Runner = noRecordRunner{inner: execx.DryRun{Delay: time.Millisecond}}
		app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
		pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
		press := func(keys ...string) {
			for _, k := range keys {
				pump(t, app, key(k))
			}
		}
		press("3", "enter", "enter")
		// The second walk finds the record the first left, and types the
		// cluster in past it.
		if scr := app.cur.(*upgradeSourceScreen); scr.mode == "records" {
			press("2", "enter")
		}
		typeText(t, app, "acme")
		press("enter", "enter", "enter", "m")
		typeText(t, app, snapshot.Commit)
		press("enter")
		typeText(t, app, version)
		press("enter", "enter") // the form, then pre-built images
		typeReleaseImages(t, app)
		if app.mach.Current() != state.UpgradePlan {
			t.Fatalf("after images: %v", app.mach.Current())
		}
		return app
	}

	app := walk(t, testImageTag)
	plan := app.cur.(*upgradePlanScreen)
	if plan.blocked == "" || plan.fetch != nil {
		t.Fatalf("upgrading %s onto itself should be refused, got blocked=%q", testImageTag, plan.blocked)
	}
	if view := app.View(); !strings.Contains(view, "the cluster already runs that") {
		t.Errorf("plan view should say why:\n%s", view)
	}
	pump(t, app, key("b"))
	if app.mach.Current() != state.Images {
		t.Fatalf("back from the refusal should return to the images step, got %v", app.mach.Current())
	}

	st := state.NewSetup()
	st.ProjectID = "acme"
	record, err := snapshot.RecordPath(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("ko:\n  dockerRepo: us-west1-docker.pkg.dev/acme/ate-images\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	app = walk(t, "substrate-0123456789ab")
	if plan := app.cur.(*upgradePlanScreen); !strings.Contains(plan.blocked, "build from source") {
		t.Errorf("moving a source install to pre-built images should be refused, got %q", plan.blocked)
	}
}

// The first screen says which upgrades the track supports before anyone
// picks it.
func TestWelcomeSaysWhichUpgradesAreSupported(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 50})
	if view := app.View(); !strings.Contains(view, "later patch release") || !strings.Contains(view, "next minor release") {
		t.Errorf("welcome should say which upgrades are supported:\n%s", view)
	}
}

// Without a cache directory the trees would land relative to the working
// directory, and be swept from there; the track is refused up front.
func TestUpgradeTrackNeedsACacheDirectory(t *testing.T) {
	app := testApp(t)
	app.deps.UpgradeDir = ""
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	pump(t, app, key("3"))
	pump(t, app, key("enter"))
	if app.mach.Current() != state.Welcome {
		t.Fatalf("the upgrade track should not start: %v", app.mach.Current())
	}
	if view := app.View(); !strings.Contains(view, "could not be located") {
		t.Errorf("welcome should say why:\n%s", view)
	}
	pump(t, app, key("1"))
	pump(t, app, key("enter"))
	if app.mach.Current() != state.CheckSetup {
		t.Fatalf("the install track should still start: %v", app.mach.Current())
	}
}

// hangingRunner never finishes the cluster read until its context ends, as a
// gcloud or kubectl that hangs would; it replays everything else.
type hangingRunner struct {
	inner execx.Runner
	ctx   context.Context
}

func (r *hangingRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label != "read the installed Substrate" {
		return r.inner.Start(ctx, spec)
	}
	r.ctx = ctx
	ch := make(chan execx.Event, 1)
	go func() {
		<-ctx.Done()
		ch <- execx.Event{Done: true, Err: ctx.Err()}
		close(ch)
	}()
	return ch
}

// A read that hangs can be cancelled with esc, which ends the process behind
// it rather than leaving a late get-credentials to retarget kubectl.
func TestUpgradeTrackCancelsAHangingRead(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	runner := &hangingRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	app.deps.Runner = runner
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter", "enter")
	typeText(t, app, "acme")
	scr := app.cur.(*upgradeSourceScreen)
	press("enter", "enter") // cluster and location keep their defaults
	// The submit is fed by hand and its command dropped: start() has
	// already handed the runner its context, and the read command would
	// block on a channel that only closes with that context.
	app.Update(key("enter"))
	if scr.mode != "reading" || runner.ctx == nil || runner.ctx.Err() != nil {
		t.Fatalf("the read should be running: mode=%s ctx=%v", scr.mode, runner.ctx)
	}
	app.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if scr.mode != "target" || runner.ctx.Err() == nil {
		t.Errorf("esc should cancel the read and return to the form: mode=%s ctxErr=%v", scr.mode, runner.ctx.Err())
	}
}

// failsForRunner fails the cluster read of one cluster and replays the rest.
type failsForRunner struct {
	inner   execx.Runner
	cluster string
}

func (r failsForRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label != "read the installed Substrate" || !strings.Contains(spec.Display, r.cluster) {
		return r.inner.Start(ctx, spec)
	}
	ch := make(chan execx.Event, 1)
	ch <- execx.Event{Done: true, Err: errors.New("error: Unauthorized")}
	close(ch)
	return ch
}

// What a read learned belongs to the cluster it named: retargeting another
// cluster whose read fails must not offer the first cluster's facts as the
// second's.
func TestUpgradeTrackForgetsTheInstalledSideOnRetarget(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.Runner = failsForRunner{inner: execx.DryRun{Delay: time.Millisecond}, cluster: "other-cluster"}
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter", "enter")
	typeText(t, app, "acme")
	press("enter", "enter", "enter")
	st := app.deps.Setup
	if app.mach.Current() != state.Images || st.InstalledCommit == "" || st.InstalledVersion == "" {
		t.Fatalf("first read should have succeeded: %v %+v", app.mach.Current(), st)
	}
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc}) // back to the cluster form
	scr := app.cur.(*upgradeSourceScreen)
	if app.mach.Current() != state.UpgradeSource || scr.mode != "target" {
		t.Fatalf("esc from images should return to the cluster form: %v mode=%s", app.mach.Current(), scr.mode)
	}
	press("enter") // project → cluster
	scr.fields[scr.focus].SetValue("")
	typeText(t, app, "other-cluster")
	press("enter", "enter") // location → read, which fails
	if scr.mode != "reading" || scr.comp.failed == nil {
		t.Fatalf("second read should fail: mode=%s failed=%v", scr.mode, scr.comp.failed)
	}
	press("m")
	if scr.value(0) != "" || scr.value(1) != "" {
		t.Errorf("manual form offers the first cluster's facts: %q %q", scr.value(0), scr.value(1))
	}
}

// Backing out of the final screen takes its summary with it: what is printed
// on exit describes the screen the user left from.
func TestBackFromCompleteClearsCompleted(t *testing.T) {
	t.Setenv("ATE_RECORD_DIR", t.TempDir())
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)
	app.deps.UpgradeDir = filepath.Join(t.TempDir(), "upgrades")
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("3", "enter", "enter")
	typeText(t, app, "acme")
	press("enter", "enter", "enter") // the installed cluster is read
	press("enter")                   // pre-built images
	typeReleaseImages(t, app)
	press("enter", "enter") // the plan: set up ~/ate-upgrade, then finish
	if app.mach.Current() != state.Complete || !app.Completed {
		t.Fatalf("expected the upgrade to be prepared: %v completed=%v", app.mach.Current(), app.Completed)
	}
	pump(t, app, navBack)
	if app.mach.Current() != state.UpgradePlan || app.Completed {
		t.Errorf("back from Complete: %v completed=%v", app.mach.Current(), app.Completed)
	}
}

type installedClusterRunner struct {
	inner   execx.Runner
	version string
	calls   *int
}

// installedLine is what CheckInstalled prints for a running install whose API
// server runs an image tagged version, or for a bare namespace when version
// is empty.
func installedLine(version string) string {
	if version == "" {
		return "SUBSTRATE_GKE_INSTALLED true"
	}
	return "SUBSTRATE_GKE_INSTALLED true atelet image=ghcr.io/agent-substrate/substrate/ate-api-server:" + version + "@sha256:" + strings.Repeat("0", 64)
}

func (r installedClusterRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label == "check for existing Substrate installation" {
		if r.calls != nil {
			*r.calls++
		}
		ch := make(chan execx.Event, 2)
		ch <- execx.Event{Line: installedLine(r.version)}
		ch <- execx.Event{Done: true}
		close(ch)
		return ch
	}
	return r.inner.Start(ctx, spec)
}

// pressToCluster walks a fresh app to the cluster screen.
func pressToCluster(t *testing.T, app *App) func(keys ...string) {
	t.Helper()
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	press("enter") // welcome -> doctor
	press("enter") // doctor -> images
	press("enter") // pre-built images
	typeReleaseImages(t, app)
	press("enter", "enter", "enter") // project fields -> cluster
	if app.mach.Current() != state.Cluster {
		t.Fatalf("after project: %v", app.mach.Current())
	}
	return press
}

func TestClusterScreenBlocksAlreadyInstalledCluster(t *testing.T) {
	app := testApp(t)
	calls := 0
	app.deps.Runner = installedClusterRunner{inner: execx.DryRun{Delay: time.Millisecond}, version: "substrate-71e7623", calls: &calls}
	press := pressToCluster(t, app)
	// The list load already background-probed the four substrate-ready
	// clusters (substrate-ga is ready through v1). substrate-poc's verdict is
	// dropped so that selecting it probes fresh — the path a cluster whose
	// background probe failed takes. (A cluster below the floor is rejected
	// before any probe, so only a ready one can reach the guard.)
	if calls != 4 {
		t.Fatalf("background probes on load = %d, want 4", calls)
	}
	scr := app.cur.(*clusterScreen)
	delete(scr.probed, "substrate-poc/us-west1-c")

	press("1", "enter") // pick substrate-poc (us-west1-c)
	// Must NOT advance to Provision! Must stay at Cluster and enter "installed" mode
	if app.mach.Current() != state.Cluster {
		t.Fatalf("wizard should remain on Cluster step when installed, got: %v", app.mach.Current())
	}
	if scr.mode != "installed" {
		t.Fatalf("clusterScreen mode = %q, want %q", scr.mode, "installed")
	}

	view := app.View()
	if !strings.Contains(view, "already runs Substrate") || !strings.Contains(view, "substrate-71e7623") {
		t.Errorf("view missing installed version warning:\n%s", view)
	}
	// The panel wraps its text to fit, so the phrase may span a line break;
	// flattened from the screen alone, since in the whole view the sidebar's
	// rows would fall between the halves.
	if panel := flat(scr.View(87)); !strings.Contains(panel, "Upgrade an installed cluster") {
		t.Errorf("view missing upgrade track recommendation:\n%s", panel)
	}
	// The cleanup commands themselves are printed when the wizard exits on
	// the guard, where they can be copied without the panel's borders; the
	// panel says so and the exit notes carry them.
	if !strings.Contains(flat(view), "prints the GCP cleanup commands") {
		t.Errorf("view missing the pointer to the cleanup commands:\n%s", view)
	}
	// The notes start with the teardown that keeps the cluster (see
	// TestGuardShowsOnlyItsClusterAndLeavesTheCleanupCommand for the rest).
	if notes := app.ExitNotes(); len(notes) != 4 || !strings.Contains(notes[0].Command, "ate-setup delete ate-system") || !strings.HasSuffix(notes[1].Command, " --keep-cluster") {
		t.Errorf("exit notes on the guard = %+v, want the control plane's teardown and the keep-cluster cleanup first", notes)
	}

	// Pressing esc returns to cluster list
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc})
	if scr.mode != "list" {
		t.Errorf("after esc: mode = %q, want list", scr.mode)
	}
	// An aborted selection must leave nothing behind: neither the rejected
	// cluster's name nor a bucket derived from it.
	st := app.deps.Setup
	if st.ClusterName != "substrate-test" || st.Zone != "us-west1-c" || st.BucketName != "" {
		t.Errorf("aborted selection leaked into Setup: cluster=%q zone=%q bucket=%q",
			st.ClusterName, st.Zone, st.BucketName)
	}
	// Back in the list, the probe's verdict is visible on the row — distinct
	// from the "substrate-ready" capability badge, which rightly stays.
	// " installed" matches the long badge ("· substrate installed") and the
	// short one ("· installed") the list uses when the long ones do not fit,
	// but not the dry-run cluster named substrate-installed.
	if view := app.View(); !strings.Contains(view, " installed") {
		t.Errorf("list row missing the installed badge:\n%s", view)
	}
	// Re-selecting the same cluster answers from the cache instead of paying
	// another gcloud+kubectl round trip.
	press("enter")
	if scr.mode != "installed" || calls != 5 {
		t.Errorf("re-selection: mode=%q probes=%d, want installed from cache after 5 probes", scr.mode, calls)
	}
	// Pressing 'r' invalidates the cache and re-probes.
	press("r")
	if scr.mode != "installed" || calls != 6 {
		t.Errorf("re-probe: mode=%q probes=%d, want installed after 6 probes", scr.mode, calls)
	}
}

// specLabelRunner records the label of every spec it is asked to run.
type specLabelRunner struct {
	inner  execx.Runner
	labels *[]string
}

func (r specLabelRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	*r.labels = append(*r.labels, spec.Label)
	return r.inner.Start(ctx, spec)
}

// A cluster below the floor that already runs Substrate gets the rejection,
// not the reinstall guard. The guard's remedy — [t], type the name, tear
// Substrate down, install here — would end at the rejection anyway, after
// the teardown: the destructive step before the dead end. Seen on a 1.36
// control plane and on a 1.37 control plane with a 1.36 pool, both running
// Substrate. The probe does not run on such a cluster — nothing it could
// find changes the answer — and a verdict already cached is not consulted
// either.
func TestUnsupportedInstalledClusterIsRejectedBeforeTheGuard(t *testing.T) {
	for _, tc := range []struct{ row, name, location string }{
		{"2", "legacy-prod", "us-central1"}, // 1.33 control plane
		{"3", "ml-staging", "us-central1"},  // 1.37 control plane, 1.36 pools
	} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cached=%v", tc.name, cached), func(t *testing.T) {
				app := testApp(t)
				calls := 0
				var labels []string
				app.deps.Runner = specLabelRunner{labels: &labels, inner: installedClusterRunner{
					inner: execx.DryRun{Delay: time.Millisecond}, version: "v0.6.0-41", calls: &calls}}
				press := pressToCluster(t, app)
				scr := app.cur.(*clusterScreen)
				if cached {
					scr.probed[tc.name+"/"+tc.location] = snapshot.InstalledProbe{Installed: true, Atelet: true, Version: "v0.6.0-41"}
				}
				probes := calls

				press(tc.row, "enter")
				if scr.mode != "confirm" {
					t.Fatalf("%s running Substrate: mode = %q, want the rejection", tc.name, scr.mode)
				}
				if calls != probes {
					t.Errorf("the install probe ran on a cluster below the floor (%d probes, had %d)", calls, probes)
				}
				view := flat(app.View())
				floor := gcp.MinSupportedRelease.String()
				if !strings.Contains(view, tc.name+" is below "+floor) {
					t.Errorf("rejection missing from the view:\n%s", view)
				}
				if strings.Contains(view, "already runs Substrate") || strings.Contains(view, "[t]") {
					t.Errorf("the rejection reads like the guard, teardown offer included:\n%s", view)
				}
				if hints := scr.Hints(); len(hints) != 1 || hints[0].Key != "esc" {
					t.Errorf("hints on the rejection = %+v, want only esc", hints)
				}

				// The guard's path from here: [t], the cluster's name, enter.
				// None of it may reach a teardown.
				press("t")
				if scr.mode == "teardown-confirm" {
					t.Fatal("[t] on the rejection opened the teardown prompt")
				}
				for _, r := range tc.name {
					press(string(r))
				}
				press("enter")
				if scr.mode == "teardown-confirm" || scr.mode == "teardown" {
					t.Errorf("after [t], the name and enter: mode = %q", scr.mode)
				}
				if slices.Contains(labels, "ate-setup delete ate-system") {
					t.Errorf("a teardown ran on a cluster below the floor: %v", labels)
				}
				if app.mach.Current() != state.Cluster {
					t.Errorf("left the cluster step: %v", app.mach.Current())
				}

				// Typed by name on the create row, it is the same cluster
				// and gets the same rejection.
				pump(t, app, tea.KeyMsg{Type: tea.KeyEsc})
				scr.cursor = len(scr.clusters)
				press("enter")
				scr.nameInput.SetValue(tc.name)
				press("enter")
				if scr.mode != "confirm" || calls != probes {
					t.Errorf("typed %s: mode = %q, probes = %d (had %d), want the rejection without a probe", tc.name, scr.mode, calls, probes)
				}
			})
		}
	}
}

// The list learns install state on its own: substrate-ready clusters are
// probed in the background as the list loads, so their rows carry a badge
// without the user selecting anything. Not-ready clusters are skipped —
// they cannot take an install, so their state decides nothing.
func TestListBackgroundProbesReadyClusters(t *testing.T) {
	app := testApp(t)
	calls := 0
	app.deps.Runner = installedClusterRunner{inner: execx.DryRun{Delay: time.Millisecond}, version: "substrate-0b3d2d078f64", calls: &calls}
	pressToCluster(t, app)

	if calls != 4 {
		t.Fatalf("background probes = %d, want 4 (only the substrate-ready clusters)", calls)
	}
	if view := app.View(); !strings.Contains(view, " installed") {
		t.Errorf("list row missing the background-probed badge:\n%s", view)
	}
}

// A --dry-run walkthrough shows the guard's whole story off the fixture
// clusters: badges from the background probes, the blocked panel, a
// simulated teardown that ends clean instead of replaying "installed", and a
// provision screen that no longer warns about a cluster's managed Filestore
// driver, since bootstrap leaves it alone. A screen nobody can reach without a
// GCP project is a screen that regresses unseen.
func TestDryRunShowsGuardStates(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)

	view := app.View()
	// With a leading space, so the cluster names substrate-installed and
	// substrate-partial cannot satisfy them; the short and long badges both do.
	for _, want := range []string{" installed", " partial"} {
		if !strings.Contains(view, want) {
			t.Errorf("dry-run list missing %q badge:\n%s", want, view)
		}
	}
	press("5", "enter") // substrate-installed
	scr := app.cur.(*clusterScreen)
	if scr.mode != "installed" {
		t.Fatalf("mode = %q, want installed", scr.mode)
	}
	press("t")
	typeText(t, app, "substrate-installed")
	press("enter") // simulated teardown, then the install continues
	if app.mach.Current() != state.Provision || app.deps.Setup.ClusterName != "substrate-installed" {
		t.Errorf("after dry-run teardown: step=%v cluster=%q, want Provision/substrate-installed",
			app.mach.Current(), app.deps.Setup.ClusterName)
	}

	poc := testApp(t)
	press = pressToCluster(t, poc)
	press("4", "enter") // substrate-ga, ready, managed Filestore driver on
	if poc.mach.Current() != state.Provision || strings.Contains(flat(poc.cur.View(120)), "managed Filestore") {
		t.Errorf("substrate-ga: step=%v, want Provision without a Filestore warning:\n%s", poc.mach.Current(), poc.cur.View(120))
	}
}

// networkScreen is a cluster screen showing one hand-written cluster, driven
// directly so a test controls its network configuration.
func networkScreen(t *testing.T, c gcp.Cluster) (*clusterScreen, func(tea.Msg)) {
	t.Helper()
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
	}
	deps.Setup.ProjectID = "acme"
	s := newClusterScreen(deps)
	drive := func(msg tea.Msg) {
		t.Helper()
		for queue := []tea.Msg{msg}; len(queue) > 0; {
			m := queue[0]
			queue = queue[1:]
			queue = append(queue, runCmd(s.Update(m))...)
		}
	}
	drive(clustersMsg{owner: s, clusters: []gcp.Cluster{c}})
	s.cursor = 0
	return s, drive
}

// An existing cluster carries its own network into Setup for bootstrap — here
// a subnet GKE named for it, the usual case — rather than the "default"
// settings meant for a new cluster, which would have bootstrap warn about
// three differences that are not problems.
func TestChoosingAnExistingClusterRecordsItsOwnNetwork(t *testing.T) {
	s, drive := networkScreen(t, gcp.Cluster{
		Name: "prod", Location: "us-central1-a", Status: "RUNNING", MasterVersion: "1.37.1-gke.1000000",
		NodeCount: 3, BetaAPIs: gcp.RequiredBetaAPIs, DataplaneV2: true,
		Network:    "projects/acme/global/networks/default",
		Subnetwork: "projects/acme/regions/us-central1/subnetworks/gke-prod-subnet-55edbf1e",
	})
	drive(key("enter"))
	st := s.deps.Setup
	if st.ClusterName != "prod" || st.ClusterIsNew {
		t.Fatalf("prod was not chosen: cluster=%q new=%v mode=%q", st.ClusterName, st.ClusterIsNew, s.mode)
	}
	if st.ClusterNetwork != "default" || st.ClusterSubnetwork != "gke-prod-subnet-55edbf1e" || !st.ClusterDataplaneV2 {
		t.Errorf("recorded network=%q subnetwork=%q dpv2=%v, want the cluster's own",
			st.ClusterNetwork, st.ClusterSubnetwork, st.ClusterDataplaneV2)
	}
}

// Bootstrap leaves GKE's managed Filestore CSI driver alone, so provision says
// nothing about it. The optional Filestore step turns it off before installing
// Substrate's driver, so on an existing cluster with the driver on that step
// warns, and its skip option says the managed driver stays. A new cluster has
// the driver off and gets no warning.
func TestTheManagedFilestoreDriverIsNotTurnedOffSilently(t *testing.T) {
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
	}
	st := deps.Setup
	st.ProjectID, st.ClusterName, st.ClusterIsNew, st.ClusterFilestoreAddon = "acme", "prod", false, true

	if view := newProvisionScreen(deps).View(120); strings.Contains(flat(view), "managed Filestore") {
		t.Errorf("provision should not mention the managed Filestore driver:\n%s", view)
	}
	if view := flat(newFilestoreScreen(deps).View(120)); !strings.Contains(view, "Installing turns it off first") || !strings.Contains(view, "keep GKE's managed Filestore CSI driver") {
		t.Errorf("the Filestore step should say installing turns the driver off and skipping keeps it:\n%s", view)
	}

	st.ClusterIsNew = true
	if view := newProvisionScreen(deps).View(120); strings.Contains(flat(view), "managed Filestore") {
		t.Errorf("a new cluster should get no Filestore warning:\n%s", view)
	}
	if view := flat(newFilestoreScreen(deps).View(120)); strings.Contains(view, "is on for this cluster") {
		t.Errorf("a new cluster's Filestore step should not claim the managed driver is on:\n%s", view)
	}
}

// The flag reaches Setup from the cluster listing at selection, and does not
// survive into the create path.
func TestChoosingAClusterRecordsItsFilestoreAddon(t *testing.T) {
	s, drive := networkScreen(t, gcp.Cluster{
		Name: "prod", Location: "us-central1-a", Status: "RUNNING", MasterVersion: "1.37.1-gke.1000000",
		NodeCount: 3, BetaAPIs: gcp.RequiredBetaAPIs, FilestoreCSIAddon: true,
	})
	drive(key("enter"))
	if !s.deps.Setup.ClusterFilestoreAddon {
		t.Error("choosing a cluster with the managed Filestore driver did not record it")
	}
}

// flat collapses a rendered view to single-spaced words, dropping panel
// borders, so assertions about copy survive the panel re-wrapping it at a
// different width.
func flat(view string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("│", " ", "╭", " ", "╮", " ", "╰", " ", "╯", " ", "─", " ").Replace(view)), " ")
}

// A cluster below the floor is rejected, and what it is told to upgrade
// depends on which part is below it: GKE upgrades node pools only up to the
// control plane's version, so an old control plane has to move first. A 1.37
// cluster throughout goes straight to provision whatever its beta APIs.
func TestRejectionNamesWhatToUpgrade(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)

	press("4", "enter") // substrate-ga: 1.37 everywhere, no beta APIs
	if app.mach.Current() != state.Provision {
		t.Fatalf("a 1.37 cluster with no beta APIs: step=%v, want straight to provision", app.mach.Current())
	}

	app = testApp(t)
	press = pressToCluster(t, app)
	scr := app.cur.(*clusterScreen)
	press("3", "enter") // ml-staging: 1.37 control plane, 1.36 pools
	if scr.mode != "confirm" {
		t.Fatalf("1.36 pools: mode=%q, want the rejection", scr.mode)
	}
	floor := gcp.MinSupportedRelease.String()
	view := flat(scr.View(120))
	if !strings.Contains(view, "2 node pools run below "+floor+": default-pool, gpu-pool") || !strings.Contains(view, "Upgrade them to "+floor) {
		t.Errorf("the rejection should name the old pools and ask for their upgrade:\n%s", view)
	}
	// 'y' used to choose the cluster anyway. Bootstrap refuses a cluster
	// below the floor, so nothing can be chosen here.
	before := app.deps.Setup.ClusterName
	press("y")
	if scr.mode != "list" || app.deps.Setup.ClusterName != before {
		t.Errorf("'y' on the rejection: mode=%q cluster=%q, want the list and nothing chosen", scr.mode, app.deps.Setup.ClusterName)
	}

	press("2", "enter") // legacy-prod: 1.33 control plane
	if scr.mode != "confirm" {
		t.Fatalf("1.33 cluster: mode=%q, want the rejection", scr.mode)
	}
	view = flat(scr.View(120))
	if !strings.Contains(view, "Upgrade its control plane, then any node pool below "+floor) {
		t.Errorf("a pre-%s control plane should be asked to upgrade first:\n%s", floor, view)
	}
	if hints := scr.Hints(); len(hints) != 1 || hints[0].Key != "esc" {
		t.Errorf("the rejection should offer only esc: %+v", hints)
	}
}

// The rejection panel has to be readable in a small terminal, beside the
// sidebar: at 80×24 an earlier version was clamped after its first lines,
// hiding the remedy. Its bottom border is what gets cut first, so that is
// what is checked — also for a cluster with many old pools, whose list once
// broke names at their hyphens and clamped the panel from about 8 pools.
func TestRejectionPanelFitsSmallTerminals(t *testing.T) {
	var many []gcp.PoolVersion
	for i := range 20 {
		many = append(many, gcp.PoolVersion{Name: fmt.Sprintf("pool-%02d-workers", i), Version: "1.36.4-gke.1247000"})
	}
	hyphenBreak := regexp.MustCompile(`-\s*│`)
	for _, size := range [][2]int{{80, 24}, {100, 30}, {120, 40}} {
		app := testApp(t)
		press := pressToCluster(t, app)
		pump(t, app, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for _, row := range []string{"2", "3"} { // the two rejections
			press(row, "enter")
			if view := app.View(); !strings.Contains(view, "╰") {
				t.Errorf("%dx%d, row %s: the rejection is clamped before its end:\n%s", size[0], size[1], row, view)
			}
			press("n") // back to the list
		}

		app.cur.(*clusterScreen).clusters[2].PoolVersions = many // ml-staging
		press("3", "enter")
		view := app.View()
		if !strings.Contains(view, "╰") || !strings.Contains(flat(view), "Upgrade them to "+gcp.MinSupportedRelease.String()) {
			t.Errorf("%dx%d, 20 pools: the rejection is clamped before its remedy:\n%s", size[0], size[1], view)
		}
		if !strings.Contains(view, "pool-00-workers") || !strings.Contains(flat(view), "more") {
			t.Errorf("%dx%d, 20 pools: want the first names listed whole and the rest counted:\n%s", size[0], size[1], view)
		}
		if hyphenBreak.MatchString(view) {
			t.Errorf("%dx%d, 20 pools: a pool name is broken at a hyphen:\n%s", size[0], size[1], view)
		}
		press("n")
	}
}

// A cluster on 1.37 throughout badges ready and goes straight to provision,
// where bootstrap turns the beta APIs on anyway. Announcing that as if the
// cluster needed it, with nothing on the cluster screen to prepare the user,
// reads as the installer contradicting itself.
func TestProvisionSaysWhenTheBetaAPIsAreNotNeeded(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	press("4", "enter") // substrate-ga: 1.37 throughout, no beta APIs
	if view := flat(app.cur.View(120)); !strings.Contains(view, "needs no beta APIs, but bootstrap turns them on for every cluster") {
		t.Errorf("provision should say the update is not needed for this cluster:\n%s", view)
	}
}

// The cluster version and release channel only matter when the run creates a
// cluster, so they are advanced-track fields — but they have to actually be
// reachable there, and to reach upstream with whatever the user typed.
func TestAdvancedTrackOffersTheClusterVersionAndChannel(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}

	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	typed := func(s string) {
		for _, r := range s {
			pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}

	press("2", "enter") // welcome: advanced track
	press("enter")      // doctor
	press("1", "enter") // images: pre-built, so the registry field is left out
	typeReleaseImages(t, app)

	view := app.View()
	if !strings.Contains(view, "Cluster version") {
		t.Fatalf("advanced project screen missing the cluster version field:\n%s", view)
	}
	st := app.deps.Setup
	if st.ClusterVersion != state.DefaultClusterVersion {
		t.Fatalf("default version=%q, want %q", st.ClusterVersion, state.DefaultClusterVersion)
	}

	if st.ReleaseChannel != state.DefaultReleaseChannel {
		t.Fatalf("default channel=%q, want %q", st.ReleaseChannel, state.DefaultReleaseChannel)
	}

	// fields: 0:ProjectID, 1:Zone, 2:Bucket, 3:MachineType, 4:Network,
	// 5:Subnetwork, 6:ClusterVersion, 7:ReleaseChannel, 8:SeparateSystemNodes
	press("enter", "enter", "enter", "enter", "enter", "enter")
	pump(t, app, tea.KeyMsg{Type: tea.KeyCtrlU})
	typed("1.37.0")
	press("enter") // to the channel field
	pump(t, app, tea.KeyMsg{Type: tea.KeyCtrlU})
	typed("regular")
	press("enter", "enter") // past the system nodes field, then submit

	if app.mach.Current() != state.Cluster {
		t.Fatalf("after project: %v", app.mach.Current())
	}
	if st.ClusterVersion != "1.37.0" || st.ReleaseChannel != "regular" {
		t.Errorf("edited: version=%q channel=%q, want 1.37.0 on regular", st.ClusterVersion, st.ReleaseChannel)
	}
}

// The version field is the only thing standing between the advanced track and
// an unsupported cluster: the new-cluster path never passes the cluster
// screen's readiness check, so whatever is typed here is created and installed
// onto. A release below the floor has to stop here, and a cleared field has to
// mean the default rather than "no version", which would hand the choice to
// GKE's Regular channel and its below-the-floor default.
func TestClusterVersionFieldRefusesAnUnsupportedRelease(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, m := range runCmd(app.Init()) {
		pump(t, app, m)
	}
	press := func(keys ...string) {
		for _, k := range keys {
			pump(t, app, key(k))
		}
	}
	typed := func(s string) {
		for _, r := range s {
			pump(t, app, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}

	press("2", "enter") // welcome: advanced track
	press("enter")      // doctor
	press("1", "enter") // images: pre-built
	typeReleaseImages(t, app)
	press("enter", "enter", "enter", "enter", "enter", "enter") // to the version field

	pump(t, app, tea.KeyMsg{Type: tea.KeyCtrlU})
	typed("1.36")
	press("enter", "enter", "enter") // past the channel and system nodes fields, then submit
	if app.mach.Current() != state.Project {
		t.Fatalf("1.36 was accepted: step=%v, want to stay on the project screen", app.mach.Current())
	}
	if view := app.View(); !strings.Contains(view, "below "+gcp.MinSupportedRelease.String()) {
		t.Errorf("the refusal should name the floor:\n%s", view)
	}

	pump(t, app, tea.KeyMsg{Type: tea.KeyCtrlU})
	press("enter", "enter", "enter")
	if app.mach.Current() != state.Cluster {
		t.Fatalf("an empty version was refused: step=%v, want Cluster", app.mach.Current())
	}
	if got := app.deps.Setup.ClusterVersion; got != state.DefaultClusterVersion {
		t.Errorf("an empty version became %q, want the default %q", got, state.DefaultClusterVersion)
	}
}

// The advanced track lets the user pick the release a new cluster comes up at,
// so the rejection panel's alternative must quote that choice. Someone who
// asked for 1.38 and is told new clusters come at the default 1.37 has reason
// to doubt the rest.
func TestRejectionQuotesTheChosenClusterVersion(t *testing.T) {
	app := testApp(t)
	app.deps.Setup.ClusterVersion = "1.38"
	press := pressToCluster(t, app)

	press("3", "enter") // ml-staging: 1.36 pools
	view := flat(app.View())
	if !strings.Contains(view, "made at 1.38.") {
		t.Errorf("the rejection should quote the chosen version 1.38:\n%s", view)
	}
	if strings.Contains(view, "made at "+state.DefaultClusterVersion) {
		t.Errorf("the rejection quotes the default rather than the chosen version:\n%s", view)
	}
}

// On a cluster without the beta APIs, provision is about to run a
// control-plane update of about ten minutes. A provision screen that promises
// to "only fill in the bucket" and a checklist that says it is creating the
// cluster leave the user thinking the install has hung.
func TestProvisionSaysWhenItTurnsOnTheBetaAPIs(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	press("4", "enter") // substrate-ga: ready through v1, but bootstrap still enables the beta APIs
	if app.mach.Current() != state.Provision || !app.deps.Setup.EnableBetaAPIs {
		t.Fatalf("step=%v EnableBetaAPIs=%v, want Provision/true", app.mach.Current(), app.deps.Setup.EnableBetaAPIs)
	}
	// substrate-ga needs no beta APIs, so its header is the "done anyway"
	// one (TestProvisionSaysWhenTheBetaAPIsAreNotNeeded); the checklist
	// still names the update, because bootstrap still makes it.
	view := flat(app.cur.View(120))
	if !strings.Contains(view, "Turn on the beta PodCertificate APIs (control-plane update)") {
		t.Errorf("provision's checklist should name the beta-API update:\n%s", view)
	}
	if strings.Contains(view, "only fills in the bucket") {
		t.Errorf("provision on a cluster without the beta APIs: wrong header:\n%s", view)
	}

	ready := testApp(t)
	press = pressToCluster(t, ready)
	press("1", "enter") // substrate-poc: ready
	if ready.mach.Current() != state.Provision || ready.deps.Setup.EnableBetaAPIs {
		t.Errorf("a ready cluster: step=%v EnableBetaAPIs=%v, want Provision/false",
			ready.mach.Current(), ready.deps.Setup.EnableBetaAPIs)
	}
}

// Every mode but the list and the name prompt reads one cluster through the
// cursor, and a reload resets the cursor. With two reloads in flight, the
// second can land while a confirmation is open; it must keep the selection if
// the cluster is still listed, and drop back to the list if it is not, rather
// than index past the end of the new list and crash the wizard.
func TestAReloadDuringTheConfirmationKeepsTheSelection(t *testing.T) {
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
	}
	deps.Setup.ProjectID = "acme"
	s := newClusterScreen(deps)
	drive := func(msg tea.Msg) {
		t.Helper()
		for queue := []tea.Msg{msg}; len(queue) > 0; {
			m := queue[0]
			queue = queue[1:]
			queue = append(queue, runCmd(s.Update(m))...)
		}
	}
	clusters, err := deps.GCP.ListClusters(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	drive(clustersMsg{owner: s, clusters: clusters})
	s.cursor = 2 // ml-staging: 1.36 pools
	drive(key("enter"))
	if s.mode != "confirm" {
		t.Fatalf("mode = %q, want confirm", s.mode)
	}

	drive(clustersMsg{owner: s, clusters: clusters})
	if s.mode != "confirm" || s.clusters[s.cursor].Name != "ml-staging" {
		t.Errorf("reload with the cluster still listed: mode=%q cursor=%d, want confirm on ml-staging", s.mode, s.cursor)
	}
	_ = s.View(120)

	drive(clustersMsg{owner: s, clusters: clusters[:1]})
	if s.mode != "list" {
		t.Errorf("reload without the cluster: mode=%q, want list", s.mode)
	}
	_ = s.View(120)
	_ = s.Hints()
}

// drivenClusterScreen is a cluster screen on the dry-run fixtures, driven
// directly so a test can deliver a clustersMsg at any moment it likes.
func drivenClusterScreen(t *testing.T) (*clusterScreen, func(tea.Msg), []gcp.Cluster) {
	t.Helper()
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
	}
	deps.Setup.ProjectID = "acme"
	s := newClusterScreen(deps)
	drive := func(msg tea.Msg) {
		t.Helper()
		for queue := []tea.Msg{msg}; len(queue) > 0; {
			m := queue[0]
			queue = queue[1:]
			queue = append(queue, runCmd(s.Update(m))...)
		}
	}
	clusters, err := deps.GCP.ListClusters(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	drive(clustersMsg{owner: s, clusters: clusters})
	return s, drive, clusters
}

// A reload that lands mid-rejection after the pools were upgraded out of band
// must not leave the panel saying they are below the floor.
func TestAReloadAfterAnUpgradeLeavesTheRejection(t *testing.T) {
	s, drive, clusters := drivenClusterScreen(t)
	s.cursor = 2 // ml-staging
	drive(key("enter"))
	if s.mode != "confirm" {
		t.Fatalf("mode = %q, want confirm", s.mode)
	}
	fixed := slices.Clone(clusters)
	fixed[2].PoolVersions = []gcp.PoolVersion{{Name: "default-pool", Version: "1.37.1-gke.1000000"}}
	drive(clustersMsg{owner: s, clusters: fixed})
	if s.mode != "list" || s.clusters[s.cursor].Name != "ml-staging" {
		t.Errorf("mode=%q cursor=%d, want the list with ml-staging still selected", s.mode, s.cursor)
	}
}

// A reload is no reason to disturb work in progress on the selected cluster.
// A failed one would otherwise empty the list under an open confirmation, and
// one that lands during a teardown would swap the list the teardown's
// completion reads its cluster from — or, as an earlier version did, stop the
// ate-setup delete partway through.
func TestAReloadDoesNotDisturbWorkInProgress(t *testing.T) {
	s, drive, clusters := drivenClusterScreen(t)
	s.cursor = 2 // ml-staging
	drive(key("enter"))
	drive(clustersMsg{owner: s, err: errors.New("transient gcloud failure")})
	if s.mode != "confirm" || s.err != nil || len(s.clusters) != len(clusters) {
		t.Errorf("failed reload during confirm: mode=%q err=%v clusters=%d, want it ignored", s.mode, s.err, len(s.clusters))
	}

	s.mode = "teardown"
	drive(clustersMsg{owner: s, clusters: clusters[:1]})
	drive(clustersMsg{owner: s, err: errors.New("transient gcloud failure")})
	if s.mode != "teardown" || len(s.clusters) != len(clusters) || s.clusters[s.cursor].Name != "ml-staging" {
		t.Errorf("reload during teardown: mode=%q clusters=%d, want the teardown and its list untouched", s.mode, len(s.clusters))
	}
}

// A 1.37 control plane does not make 1.36 pools safe: their kubelets serve
// pod certificate projection only behind the beta gate. Such a cluster is
// rejected, with or without the beta APIs, and the panel names the old pool;
// waving it through on the control plane's version alone hangs Substrate's
// pods on those nodes.
func TestA137ControlPlaneWithOldPoolsIsRejected(t *testing.T) {
	for _, apis := range [][]string{nil, gcp.RequiredBetaAPIs} {
		s, drive, _ := drivenClusterScreen(t)
		drive(clustersMsg{owner: s, clusters: []gcp.Cluster{{
			Name: "mixed", Location: "us-west1-c", Status: "RUNNING", MasterVersion: "1.37.1-gke.1000000", NodeCount: 3,
			BetaAPIs:     apis,
			PoolVersions: []gcp.PoolVersion{{Name: "old-pool", Version: "1.36.4-gke.1247000"}, {Name: "new-pool", Version: "1.37.1-gke.1000000"}},
		}}})
		s.cursor = 0
		drive(key("enter"))
		if s.mode != "confirm" {
			t.Fatalf("beta APIs %v: mode = %q, want the rejection", apis, s.mode)
		}
		if view := flat(s.View(120)); !strings.Contains(view, "1 node pool runs below "+gcp.MinSupportedRelease.String()+": old-pool") {
			t.Errorf("beta APIs %v: the rejection should name the one old pool:\n%s", apis, view)
		}
		drive(key("y"))
		if s.mode != "list" || s.deps.Setup.ClusterName == "mixed" {
			t.Errorf("beta APIs %v: after 'y' mode=%q cluster=%q, want the list and mixed not chosen", apis, s.mode, s.deps.Setup.ClusterName)
		}
	}
}

// The version and channel have to go together, or GKE refuses the create:
// a channel only offers the versions it carries, and today 1.37 is in Rapid
// and Regular but not Stable. The installer asks GKE which channel carries what (canned under
// --dry-run) and says so on the project screen, pointing at a channel that
// works. It is a warning, not a wall: submitting the same pair again goes on,
// because the pair only matters if the next step creates a cluster, and GKE
// rolls versions out per location. When no channel offers the version, the
// cursor goes to the version, the field to change. Extended can never work,
// since it refuses the beta APIs setup-gcp turns on, so it is refused outright.
func TestTheChannelHasToOfferTheVersion(t *testing.T) {
	// The project screen alone, not a walk through the wizard to reach it:
	// the walk cost ~35 s of the ui package's 10-minute budget.
	deps := testApp(t).deps
	deps.Setup.Track = state.TrackAdvanced
	deps.Setup.ImageRepo, deps.Setup.ImageTag = testImageRepo, testImageTag
	deps.Setup.ProjectID = "acme"
	scr := newProjectScreen(deps)
	set := func(label, value string) {
		_, at := scr.fieldValue(label)
		scr.fields[at].input.SetValue(value)
	}
	// submit runs one submit through to its result and reports whether the
	// screen moved on.
	submit := func() bool {
		advanced := false
		for _, m := range runCmd(scr.submit()) {
			for _, n := range runCmd(scr.Update(m)) {
				if n == navNext {
					advanced = true
				}
			}
		}
		return advanced
	}

	set(clusterVersionLabel, "1.99")
	if submit() || !strings.Contains(scr.errText, "no channel that offers version 1.99") {
		t.Fatalf("1.99 should be flagged, got %q", scr.errText)
	}
	if _, at := scr.fieldValue(clusterVersionLabel); scr.focus != at {
		t.Errorf("no channel offers the version, so the cursor belongs on the version field; focus=%d want %d", scr.focus, at)
	}

	set(clusterVersionLabel, "1.37")
	set(releaseChannelLabel, "extended")
	if submit() || !strings.Contains(scr.errText, "extended channel does not allow the beta APIs") {
		t.Errorf("extended should be refused with its reason, got %q", scr.errText)
	}

	set(releaseChannelLabel, "stable")
	if submit() {
		t.Fatal("1.37 on stable went through without a word")
	}
	if !strings.Contains(scr.errText, "stable channel does not offer version 1.37") || !strings.Contains(scr.errText, "rapid and regular do") {
		t.Errorf("the warning should say stable lacks 1.37 and rapid and regular have it, got %q", scr.errText)
	}

	// An edit anywhere re-arms the warning: the check is per location, so
	// acknowledging it for one zone must not wave a different zone through.
	// A real keystroke, since that is where the reset lives.
	scr.setFocus(1) // the zone
	scr.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	set("Cluster location (zone)", "us-central1-a")
	if submit() || !strings.Contains(scr.errText, "stable channel does not offer version 1.37 in us-central1-a") {
		t.Fatalf("after editing the zone the warning should come back, got %q", scr.errText)
	}

	if !submit() || deps.Setup.ReleaseChannel != "stable" {
		t.Errorf("a second submit of the same pair should go on: channel=%q err=%q", deps.Setup.ReleaseChannel, scr.errText)
	}
}

// The channel lookup is advisory and silent when GKE cannot be asked, except
// when it is what ran out the submit's deadline: then it has to say "timed
// out" like every other check (#59), or the submit advances after 30 seconds
// with no word. Esc cancels rather than times out, and that stays silent.
func TestAChannelLookupThatTimesOutSaysSo(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if problem, _ := channelProblem(expired, &gcp.Client{}, "acme", "us-central1-a", "1.37", "rapid"); !strings.Contains(problem, "timed out") {
		t.Errorf("a lookup cut off by the deadline should say so, got %q", problem)
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if problem, _ := channelProblem(cancelled, &gcp.Client{}, "acme", "us-central1-a", "1.37", "rapid"); problem != "" {
		t.Errorf("a cancelled lookup should stay silent, got %q", problem)
	}
}

// The cluster list is read for its badges, and a row wider than the list is
// cut at the edge, badge first — which at 80 columns, beside the sidebar,
// was every row. So at every width a row has to fit and keep its badge, the
// rows have to share one layout so their columns line up, and names stay
// whole until nothing else is left to drop: clusters often share a prefix,
// and truncated they look alike.
func TestClusterRowsFitAndKeepTheirBadges(t *testing.T) {
	clusters, err := (&gcp.Client{DryRun: true}).ListClusters(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	badges := make([]string, len(clusters))
	shorts := make([]string, len(clusters))
	for i := range clusters {
		badges[i], shorts[i] = "✓ substrate-ready · substrate installed", "✓ ready · installed"
	}
	for _, width := range []int{30, 45, 65, 85, 120, 200} {
		rows := clusterRows(clusters, badges, shorts, width)
		if len(rows) != len(clusters) {
			t.Fatalf("width %d: %d rows for %d clusters", width, len(rows), len(clusters))
		}
		badgeAt := -1
		for i, row := range rows {
			if lipgloss.Width(row) > width && width >= 45 {
				t.Errorf("width %d: row %d is %d wide:\n%s", width, i, lipgloss.Width(row), row)
			}
			if !strings.HasSuffix(row, badges[i]) && !strings.HasSuffix(row, shorts[i]) {
				t.Errorf("width %d: row %d lost its badge: %q", width, i, row)
			}
			at := strings.Index(row, "✓")
			if badgeAt >= 0 && at != badgeAt {
				t.Errorf("width %d: badges do not line up (%d vs %d):\n%s", width, at, badgeAt, strings.Join(rows, "\n"))
			}
			badgeAt = at
			if width >= 45 && !strings.Contains(row, clusters[i].Name) {
				t.Errorf("width %d: %q was truncated while columns could have gone: %q", width, clusters[i].Name, row)
			}
		}
		if width >= 200 && !strings.Contains(rows[0], clusters[0].MasterVersion) {
			t.Errorf("width %d: the full layout should be used when it fits: %q", width, rows[0])
		}
	}
}

// Outside --dry-run the teardown must re-probe for real: the runner flips to
// clean only after the delete spec has run, and the screen has to see that
// rather than assume it.
func TestTeardownReprobesForReal(t *testing.T) {
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  &teardownClusterRunner{inner: execx.DryRun{Delay: time.Millisecond}},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
	}
	deps.Setup.ProjectID = "acme"
	s := newClusterScreen(deps)
	drive := func(msg tea.Msg) {
		t.Helper()
		for queue := []tea.Msg{msg}; len(queue) > 0; {
			m := queue[0]
			queue = queue[1:]
			queue = append(queue, runCmd(s.Update(m))...)
		}
	}
	clusters, err := deps.GCP.ListClusters(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	drive(clustersMsg{owner: s, clusters: clusters})
	s.cursor = 0 // substrate-poc, background-probed as installed
	drive(key("enter"))
	if s.mode != "installed" {
		t.Fatalf("mode = %q, want installed", s.mode)
	}
	drive(key("t"))
	drive(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("substrate-poc"), Paste: true})
	drive(key("enter"))
	if deps.Setup.ClusterName != "substrate-poc" {
		t.Errorf("teardown+reprobe: mode=%q cluster=%q, want substrate-poc chosen after the clean reprobe",
			s.mode, deps.Setup.ClusterName)
	}
}

// Typing an installed cluster's name into "Create a new cluster" must hit
// the same guard as selecting it: Bootstrap is idempotent, so an adopted
// existing cluster would otherwise get the exact mixed-version install the
// guard exists to prevent.
func TestTypedInstalledClusterNameIsStillGuarded(t *testing.T) {
	app := testApp(t)
	app.deps.Runner = installedClusterRunner{inner: execx.DryRun{Delay: time.Millisecond}, version: "substrate-71e7623"}
	press := pressToCluster(t, app)

	press("enter") // cursor defaults to "Create a new cluster" -> name mode
	scr := app.cur.(*clusterScreen)
	if scr.mode != "name" {
		t.Fatalf("mode = %q, want name", scr.mode)
	}
	scr.nameInput.SetValue("substrate-poc")
	press("enter")
	if app.mach.Current() != state.Cluster || scr.mode != "installed" {
		t.Fatalf("typed installed cluster: step=%v mode=%q, want Cluster/installed", app.mach.Current(), scr.mode)
	}
	if app.deps.Setup.ClusterName != "substrate-test" || app.deps.Setup.ClusterIsNew {
		t.Errorf("blocked name leaked into Setup: %q (new=%v)", app.deps.Setup.ClusterName, app.deps.Setup.ClusterIsNew)
	}
}

// The create prompt checks the name against GKE's rule as it is typed and
// names the rule broken; [enter] on a bad name stays on the prompt instead of
// failing minutes later in bootstrap with GKE's regex (#128).
func TestCreateFormRejectsInvalidClusterName(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	press("enter") // cursor defaults to "Create a new cluster" -> name mode
	scr := app.cur.(*clusterScreen)
	if scr.mode != "name" {
		t.Fatalf("mode = %q, want name", scr.mode)
	}
	// Typed, not set: the verdict has to follow the keystrokes.
	scr.nameInput.SetValue("my-cluster")
	if view := flat(app.View()); strings.Contains(view, "Cluster name \"") {
		t.Fatalf("valid name flagged:\n%s", view)
	}
	press("_")
	if view := flat(app.View()); !strings.Contains(view, "Cluster name \"my-cluster_\" contains '_': only lowercase letters, digits and hyphens are allowed.") {
		t.Fatalf("typed underscore not flagged:\n%s", view)
	}
	for _, tc := range []struct{ name, want string }{
		{"My-Cluster", "must start with a lowercase letter"},
		{"1st-cluster", "must start with a lowercase letter"},
		{"my-cluster-", "must not end with a hyphen"},
		{"my cluster", "contains ' '"},
		{"", "A cluster name is required."},
	} {
		scr.nameInput.SetValue(tc.name)
		if view := flat(app.View()); !strings.Contains(view, tc.want) {
			t.Errorf("name %q: want %q in view:\n%s", tc.name, tc.want, view)
		}
		press("enter")
		if app.mach.Current() != state.Cluster || scr.mode != "name" {
			t.Fatalf("name %q: enter advanced: step=%v mode=%q", tc.name, app.mach.Current(), scr.mode)
		}
		if app.deps.Setup.ClusterIsNew || app.deps.Setup.ClusterName != "substrate-test" {
			t.Fatalf("name %q leaked into Setup: %q (new=%v)", tc.name, app.deps.Setup.ClusterName, app.deps.Setup.ClusterIsNew)
		}
	}
}

// A valid name shows no verdict and [enter] creates with it.
func TestCreateFormAcceptsValidClusterName(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	press("enter")
	scr := app.cur.(*clusterScreen)
	scr.nameInput.SetValue("agents-2")
	if view := flat(app.View()); strings.Contains(view, "Cluster name \"") || strings.Contains(view, "Already exists") {
		t.Fatalf("valid new name flagged:\n%s", view)
	}
	press("enter")
	if app.mach.Current() != state.Provision {
		t.Fatalf("after a valid name: %v (mode %q)", app.mach.Current(), scr.mode)
	}
	if !app.deps.Setup.ClusterIsNew || app.deps.Setup.ClusterName != "agents-2" {
		t.Errorf("Setup = %q (new=%v), want agents-2 new", app.deps.Setup.ClusterName, app.deps.Setup.ClusterIsNew)
	}
}

// A name already in the list is said to be, with where, before [enter] turns
// it into a selection of that cluster (TestTypedInstalledClusterNameIsStillGuarded).
func TestCreateFormFlagsListedClusterName(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	press("enter")
	scr := app.cur.(*clusterScreen)
	scr.nameInput.SetValue("substrate-ga")
	view := flat(app.View())
	for _, want := range []string{"Already exists in us-west1-c: [enter] selects it from the list.", "select the existing cluster"} {
		if !strings.Contains(view, want) {
			t.Fatalf("listed name: want %q in view:\n%s", want, view)
		}
	}
	press("enter")
	if app.mach.Current() != state.Provision || app.deps.Setup.ClusterIsNew || app.deps.Setup.ClusterName != "substrate-ga" {
		t.Fatalf("typed listed name: step=%v mode=%q cluster=%q new=%v, want substrate-ga selected",
			app.mach.Current(), scr.mode, app.deps.Setup.ClusterName, app.deps.Setup.ClusterIsNew)
	}
}

// teardownClusterRunner reports the cluster installed until a teardown spec
// has run, then clean — the runner-side view of [t] from the blocked panel.
type teardownClusterRunner struct {
	inner execx.Runner
	torn  bool
}

func (r *teardownClusterRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	switch spec.Label {
	case "ate-setup delete ate-system":
		r.torn = true
	case "check for existing Substrate installation":
		line := installedLine("substrate-0b3d2d078f64")
		if r.torn {
			line = "SUBSTRATE_GKE_INSTALLED false"
		}
		ch := make(chan execx.Event, 2)
		ch <- execx.Event{Line: line}
		ch <- execx.Event{Done: true}
		close(ch)
		return ch
	}
	return r.inner.Start(ctx, spec)
}

// The blocked panel can run the teardown itself: [t] asks, the cluster's name
// confirms, the delete runs (keeping the cluster), the guard re-probes, and
// the install continues on the now-clean cluster without leaving the wizard.
func TestInstalledClusterTeardownFromWizard(t *testing.T) {
	app := testApp(t)
	app.deps.Runner = &teardownClusterRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	press := pressToCluster(t, app)

	press("1", "enter") // substrate-poc, reported installed
	scr := app.cur.(*clusterScreen)
	if scr.mode != "installed" {
		t.Fatalf("mode = %q, want installed", scr.mode)
	}
	press("t")
	if scr.mode != "teardown-confirm" {
		t.Fatalf("mode = %q, want teardown-confirm", scr.mode)
	}
	// The dialog names everything the delete takes, not just the control plane.
	view := flat(app.View())
	for _, want := range []string{"delete ate-system", "suspended", "ActorTemplate, atespace, and WorkerPool", "database volume", "belong to no actor"} {
		if !strings.Contains(view, want) {
			t.Errorf("confirm view is missing %q:\n%s", want, view)
		}
	}
	// Only the exact name confirms, and its letters are typed, not taken as
	// the log viewer's [v].
	press("v")
	if scr.confirmInput.Value() != "v" {
		t.Fatalf("[v] did not type into the confirmation: %q", scr.confirmInput.Value())
	}
	pump(t, app, tea.KeyMsg{Type: tea.KeyBackspace})
	typeText(t, app, "substrate")
	press("enter")
	if scr.mode != "teardown-confirm" {
		t.Fatalf("a partial name started the teardown: mode = %q", scr.mode)
	}
	// Backing out returns to the blocked panel, not the list.
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc})
	if scr.mode != "installed" {
		t.Fatalf("after esc: mode = %q, want installed", scr.mode)
	}
	press("t")
	typeText(t, app, "substrate-poc")
	press("enter") // tear down, re-probe clean, continue the install
	if app.mach.Current() != state.Provision || app.deps.Setup.ClusterName != "substrate-poc" {
		t.Errorf("after teardown: step=%v cluster=%q, want Provision/substrate-poc",
			app.mach.Current(), app.deps.Setup.ClusterName)
	}
}

// A bare ate-system namespace with no atelet is an interrupted install, not
// a running one; upstream's deploy is documented idempotent, so the screen
// asks instead of hard-blocking with teardown as the only exit.
func TestPartialInstallOffersContinue(t *testing.T) {
	app := testApp(t)
	app.deps.Runner = installedClusterRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	press := pressToCluster(t, app)

	press("1", "enter") // substrate-poc, namespace only
	scr := app.cur.(*clusterScreen)
	if scr.mode != "partial" {
		t.Fatalf("mode = %q, want partial", scr.mode)
	}
	if view := app.View(); !strings.Contains(view, "no atelet") {
		t.Errorf("view missing partial-install explanation:\n%s", view)
	}
	press("y")
	if app.mach.Current() != state.Provision || app.deps.Setup.ClusterName != "substrate-poc" {
		t.Errorf("continue: step=%v cluster=%q, want Provision/substrate-poc",
			app.mach.Current(), app.deps.Setup.ClusterName)
	}
}

type probeFailRunner struct {
	inner execx.Runner
}

func (r probeFailRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label == "check for existing Substrate installation" {
		ch := make(chan execx.Event, 1)
		ch <- execx.Event{Done: true, Err: errors.New("error: Unauthorized")}
		close(ch)
		return ch
	}
	return r.inner.Start(ctx, spec)
}

func TestClusterScreenProbeFails(t *testing.T) {
	app := testApp(t)
	app.deps.Runner = probeFailRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	press := pressToCluster(t, app)

	press("1", "enter")
	scr := app.cur.(*clusterScreen)
	if scr.mode != "probing" || scr.comp.failed == nil {
		t.Fatalf("probe should have failed: mode=%s failed=%v", scr.mode, scr.comp.failed)
	}
	view := app.View()
	if !strings.Contains(view, "Command failed") || !strings.Contains(view, "Unauthorized") {
		t.Errorf("view missing failure message:\n%s", view)
	}

	// esc returns to list
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc})
	if scr.mode != "list" {
		t.Errorf("after esc: mode = %q, want list", scr.mode)
	}

	// A cluster gcloud lists but kubectl cannot reach must stay selectable:
	// the guard is advisory when it cannot run, not a wall. [y] proceeds
	// through the pre-existing readiness check.
	press("enter", "y")
	if app.mach.Current() != state.Provision || app.deps.Setup.ClusterName != "substrate-poc" {
		t.Errorf("continue without check: step=%v cluster=%q, want Provision/substrate-poc",
			app.mach.Current(), app.deps.Setup.ClusterName)
	}
}

func TestLogViewerOverlay(t *testing.T) {
	app := testApp(t)
	app.deps.LogPath = "/tmp/test-installer.log"
	press := pressToCluster(t, app)

	// Pick the substrate-ready cluster (1) and advance to Provision
	press("1", "enter")
	if app.mach.Current() != state.Provision {
		t.Fatalf("expected Provision step, got %v", app.mach.Current())
	}

	// Press 'v' to open log viewer overlay
	press("v")
	if app.over != overlayLog {
		t.Fatalf("expected overlayLog, got %v", app.over)
	}
	view := app.View()
	if !strings.Contains(view, "Log:") || !strings.Contains(view, "press [esc] or [v] to close") {
		t.Errorf("view missing log viewer chrome:\n%s", view)
	}

	// Press 'esc' to dismiss
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc})
	if app.over != overlayNone {
		t.Fatalf("expected overlayNone after esc, got %v", app.over)
	}

	// Test slash command /log also opens it
	press("/", "l", "o", "g", "enter")
	if app.over != overlayLog {
		t.Fatalf("expected overlayLog via /log, got %v", app.over)
	}

	// Press 'v' to toggle off
	press("v")
	if app.over != overlayNone {
		t.Fatalf("expected overlayNone after v, got %v", app.over)
	}

	// Press 'v' to reopen and verify ctrl+c triggers exit modal
	press("v")
	if app.over != overlayLog {
		t.Fatalf("expected overlayLog, got %v", app.over)
	}
	press("ctrl+c")
	if app.over != overlayExit {
		t.Fatalf("expected overlayExit after ctrl+c in log overlay, got %v", app.over)
	}
}

// errorDetailRunner fails only the provision step: earlier specs (the
// cluster probe among them) must succeed for the wizard to get there.
type errorDetailRunner struct {
	inner execx.Runner
}

func (r errorDetailRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label != "setup-gcp bootstrap" {
		return r.inner.Start(ctx, spec)
	}
	ch := make(chan execx.Event, 4)
	ch <- execx.Event{Line: "Step 1: initializing"}
	ch <- execx.Event{Line: "Error from server (Forbidden): clusterrolebindings is forbidden", Stderr: true}
	ch <- execx.Event{Line: "Cleaning up temporary resources"}
	ch <- execx.Event{Done: true, Err: errors.New("exit status 1")}
	close(ch)
	return ch
}

func TestErrorSnippetAndLogPathSurfaced(t *testing.T) {
	app := testApp(t)
	app.deps.Runner = errorDetailRunner{inner: execx.DryRun{Delay: time.Millisecond}}
	app.deps.LogPath = "/path/to/installer-run.log"
	press := pressToCluster(t, app)

	// Pick the substrate-ready cluster (1) and advance to Provision, which will fail with errorDetailRunner
	press("1", "enter")
	if app.mach.Current() != state.Provision {
		t.Fatalf("expected Provision step, got %v", app.mach.Current())
	}
	scr := app.cur.(*provisionScreen)
	if scr.comp.failed == nil {
		t.Fatalf("expected command to fail")
	}

	view := app.View()
	if !strings.Contains(view, "Command failed: exit status 1") {
		t.Errorf("view missing command failed error code:\n%s", view)
	}
	if !strings.Contains(view, "Cause: Error from server (Forbidden): clusterrolebindings is forbidden") {
		t.Errorf("view missing extracted cause:\n%s", view)
	}
	if !strings.Contains(view, "[v] to view full log") {
		t.Errorf("view missing [v] hint in error panel:\n%s", view)
	}
	if !strings.Contains(view, "/path/to/installer-run.log") {
		t.Errorf("view missing log file path:\n%s", view)
	}
}

func TestClampHeightPreservesFailure(t *testing.T) {
	// Realistic failure layout: Command failed with cause, hints, log path, and 10-line tail panel below it (18+ lines)
	var b strings.Builder
	b.WriteString("Header\nLine 1\nLine 2\nLine 3\nLine 4\n")
	b.WriteString("Command failed: exit status 1\n")
	b.WriteString("Cause: something went wrong\n\n")
	b.WriteString("Press [v] to view full log, [r] to retry.\n")
	b.WriteString("Log file: /path/to/log\n")
	b.WriteString("╭─ Log output ────────╮\n")
	for i := 1; i <= 8; i++ {
		b.WriteString(fmt.Sprintf("│ tail line %d          │\n", i))
	}
	b.WriteString("╰─────────────────────╯\n")

	content := b.String()
	// Even when the tail panel below the banner is taller than the window,
	// the failure-aware clamp keeps the banner and the guidance under it.
	clamped := clampHeightAroundFailure(content, 10)
	if !strings.Contains(clamped, "Command failed") || !strings.Contains(clamped, "Cause:") {
		t.Errorf("clampHeightAroundFailure dropped failure lines:\n%s", clamped)
	}
	if !strings.Contains(clamped, "Press [v]") {
		t.Errorf("clamp dropped the guidance below the banner:\n%s", clamped)
	}
	// The plain clamp keeps the top and never re-anchors on output content.
	if plain := clampHeight(content, 3); !strings.HasPrefix(plain, "Header") {
		t.Errorf("clampHeight no longer keeps the top:\n%s", plain)
	}
}

// TestSandboxSummary pins the three states the completion screen can report.
// The third exists because choosing micro-VM and staging its assets are
// separate steps: an install can name the runtime without having set it up.
func TestSandboxSummary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		class string
		done  bool
		want  string
	}{
		{"default is gvisor", "", false, "gVisor"},
		{"explicit gvisor", state.SandboxGVisor, false, "gVisor"},
		{"microvm staged", state.SandboxMicroVM, true, "assets staged"},
		{"microvm not staged", state.SandboxMicroVM, false, "were not staged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &state.Setup{SandboxClass: tc.class, MicroVMDeployed: tc.done}
			if got := SandboxSummary(st); !strings.Contains(got, tc.want) {
				t.Errorf("SandboxSummary() = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

// TestDemoSummary checks the summary text for gVisor and micro-VM demo deploys.
func TestDemoSummary(t *testing.T) {
	if got := DemoSummary(&state.Setup{}); got != "skipped" {
		t.Errorf("no demo: got %q, want %q", got, "skipped")
	}
	if got := DemoSummary(&state.Setup{DemoDeployed: true}); got != "counter demo deployed" {
		t.Errorf("gvisor demo: got %q", got)
	}
	if got := DemoSummary(&state.Setup{DemoDeployed: true, SandboxClass: state.SandboxMicroVM, MicroVMDeployed: false}); got != "counter demo deployed" {
		t.Errorf("unstaged microvm demo should report counter demo deployed, got %q", got)
	}
	got := DemoSummary(&state.Setup{DemoDeployed: true, SandboxClass: state.SandboxMicroVM, MicroVMDeployed: true})
	if got != "counter-microvm demo deployed" {
		t.Errorf("microvm install: got %q, want %q", got, "counter-microvm demo deployed")
	}
}

// TestMicroVMSandboxStepStagesAssetsAndDeploysMicroVMDemo verifies that the
// sandbox step (Choose your sandbox runtime) reflects the selected cluster's
// KVM status, stages the micro-VM assets when option 2 is picked, and that
// the demo step after it deploys the counter-microvm demo.
func TestMicroVMSandboxStepStagesAssetsAndDeploysMicroVMDemo(t *testing.T) {
	app := testApp(t)
	app.deps.Setup.DemoMode = true
	press := pressToCluster(t, app)

	// Pick row 1 (substrate-poc, which is KVMReady).
	press("1", "enter")
	if !app.deps.Setup.ClusterKVMReady {
		t.Fatal("ClusterKVMReady must be true for substrate-poc")
	}
	press("enter", "enter", "enter") // provision -> ingress clients (demo IDs) -> control plane -> filestore CSI
	press("s", "s")                  // skip filestore CSI and autoscaling -> sandbox
	if app.mach.Current() != state.Sandbox {
		t.Fatalf("expected Sandbox step right after Autoscaling, got %v", app.mach.Current())
	}
	if view := app.View(); !strings.Contains(view, "has a KVM-capable node pool") {
		t.Errorf("sandbox view should confirm substrate-poc has KVM:\n%s", view)
	}
	press("2", "enter") // choose Micro-VM and stage assets
	press("enter")      // continue from Sandbox -> Demo
	if app.mach.Current() != state.Demo {
		t.Fatalf("expected Demo step after Sandbox, got %v", app.mach.Current())
	}
	if !app.deps.Setup.MicroVM() || !app.deps.Setup.MicroVMDeployed {
		t.Fatalf("expected MicroVM and MicroVMDeployed to be set: %+v", app.deps.Setup)
	}
	press("1", "enter", "enter") // deploy counter-microvm demo -> Complete
	if app.mach.Current() != state.Complete {
		t.Fatalf("expected Complete step, got %v", app.mach.Current())
	}
	if view := app.View(); !strings.Contains(view, "counter-microvm") {
		t.Errorf("Complete view should mention counter-microvm:\n%s", view)
	}
}

// TestAutoscalingStepSkipsSystemPools: the pools setup-gcp creates for
// Substrate's system components and bundled PostgreSQL (labeled
// ate.dev/workloadType) are listed so the user sees why, but never offered:
// the cursor cannot reach them. With no other pool the step says so and
// leaves only the skip row.
func TestAutoscalingStepSkipsSystemPools(t *testing.T) {
	app := testApp(t)
	system := []gcp.NodePool{
		{Name: "ate-postgres", MachineType: "e2-standard-4", WorkloadType: "ate-postgres"},
		{Name: "ate-system-infra", MachineType: "e2-standard-4", WorkloadType: "ate-system-infra"},
	}
	worker := gcp.NodePool{Name: "substrate-node-pool", MachineType: "c3-standard-4"}

	scr := newAutoscalingScreen(app.deps)
	scr.Update(poolsMsg{owner: scr, pools: append(slices.Clone(system), worker)})
	out := scr.View(100)
	for _, want := range []string{
		"[1] Enable autoscaling on substrate-node-pool  (c3-standard-4)",
		"ate-postgres  (e2-standard-4) — system pool, managed by setup-gcp",
		"ate-system-infra  (e2-standard-4) — system pool, managed by setup-gcp",
		"[2] Skip — keep a fixed node count",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("autoscaling view should contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Enable autoscaling on ate-") || strings.Contains(out, "No node pool here is eligible") {
		t.Errorf("system pools must not be offered:\n%s", out)
	}
	// The worker pool is preselected; down goes to skip and no further, so
	// the two system pools are never under the cursor.
	if scr.cursor != 0 {
		t.Fatalf("cursor should start on the worker pool, got %d", scr.cursor)
	}
	scr.Update(key("j"))
	scr.Update(key("j"))
	if scr.cursor != 1 {
		t.Fatalf("cursor should stop on the skip row (1), got %d", scr.cursor)
	}
	scr.Update(key("k"))
	scr.Update(key("enter"))
	if scr.mode != "bounds" || app.deps.Setup.NodePool != "substrate-node-pool" {
		t.Fatalf("enter on the worker pool should open bounds for it: mode=%s pool=%s", scr.mode, app.deps.Setup.NodePool)
	}

	// Only system pools: nothing to choose, and enter skips the step.
	scr = newAutoscalingScreen(app.deps)
	scr.Update(poolsMsg{owner: scr, pools: system})
	out = scr.View(100)
	for _, want := range []string{
		"No node pool here is eligible for autoscaling.",
		"ate-postgres  (e2-standard-4) — system pool, managed by setup-gcp",
		"[1] Skip — keep a fixed node count",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("autoscaling view with only system pools should contain %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Enable autoscaling on") {
		t.Errorf("nothing should be offered with only system pools:\n%s", out)
	}
	if scr.cursor != 0 {
		t.Fatalf("cursor should be on the skip row, got %d", scr.cursor)
	}
	if msgs := runCmd(scr.Update(key("enter"))); len(msgs) != 1 || msgs[0] != navNext {
		t.Fatalf("enter with only system pools should skip the step, got %v", msgs)
	}
	if app.deps.Setup.AutoscaleEnabled {
		t.Error("skipping must not record autoscaling as enabled")
	}
}

func TestSandboxStepSkipFailureAndNoKVMConfirmation(t *testing.T) {
	jumpToSandbox := func(app *App) {
		app.deps.Setup.DemoMode = true
		app.mach.SetOrder(state.DemoOrder)
		pump(t, app, tea.WindowSizeMsg{Width: 100, Height: 35})
		for app.mach.Current() != state.Sandbox {
			app.mach.Next()
		}
		app.cur = app.screenFor(state.Sandbox)
	}

	t.Run("non-KVM cluster requires y confirmation or n cancels", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterName = "no-kvm-cluster"
		app.deps.Setup.ClusterKVMReady = false
		jumpToSandbox(app)

		// Pressing 2 then enter should NOT start staging yet; it asks for [y]/[n].
		pump(t, app, key("2"))
		pump(t, app, key("enter"))
		if view := app.View(); !strings.Contains(view, "Press [y] to stage anyway") {
			t.Fatalf("expected confirmation prompt on non-KVM cluster, got:\n%s", view)
		}
		if app.deps.Setup.MicroVMDeployed {
			t.Fatal("staging should not have started before pressing y")
		}

		// Pressing n cancels and resets cursor to gVisor.
		pump(t, app, key("n"))
		if strings.Contains(app.View(), "Press [y] to stage anyway") {
			t.Fatal("confirmation prompt should be dismissed after pressing n")
		}

		// Pressing 2 -> enter -> y stages the assets and sets MicroVMDeployed immediately.
		pump(t, app, key("2"))
		pump(t, app, key("enter"))
		pump(t, app, key("y"))
		if !app.deps.Setup.MicroVM() || !app.deps.Setup.MicroVMDeployed {
			t.Fatalf("expected MicroVMDeployed=true as soon as staging finishes, got %+v", app.deps.Setup)
		}
	})

	t.Run("/skip before staging resets SandboxClass to gVisor", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.SandboxClass = state.SandboxMicroVM
		app.deps.Setup.MicroVMDeployed = false
		jumpToSandbox(app)

		for _, ch := range "/skip" {
			pump(t, app, key(string(ch)))
		}
		pump(t, app, key("enter"))
		if app.mach.Current() != state.Demo {
			t.Fatalf("expected Demo step after /skip, got %v", app.mach.Current())
		}
		if app.deps.Setup.SandboxClass != state.SandboxGVisor {
			t.Errorf("SandboxClass = %q, want %q", app.deps.Setup.SandboxClass, state.SandboxGVisor)
		}
	})

	t.Run("failed stage then s resets SandboxClass to gVisor", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = true
		jumpToSandbox(app)

		scr := app.cur.(*sandboxScreen)
		app.deps.Setup.SandboxClass = state.SandboxMicroVM
		scr.comp = &execComp{failed: fmt.Errorf("staging failed")}

		pump(t, app, key("s"))
		if app.mach.Current() != state.Demo {
			t.Fatalf("expected Demo step after pressing s on failed stage, got %v", app.mach.Current())
		}
		if app.deps.Setup.SandboxClass != state.SandboxGVisor {
			t.Errorf("SandboxClass = %q, want %q", app.deps.Setup.SandboxClass, state.SandboxGVisor)
		}
	})

	t.Run("/skip while staging is running is refused", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = true
		jumpToSandbox(app)

		scr := app.cur.(*sandboxScreen)
		app.deps.Setup.SandboxClass = state.SandboxMicroVM
		scr.comp = &execComp{started: true, finished: false}

		for _, ch := range "/skip" {
			pump(t, app, key(string(ch)))
		}
		pump(t, app, key("enter"))
		if app.mach.Current() != state.Sandbox {
			t.Fatalf("expected /skip to be refused while staging is running, got step %v", app.mach.Current())
		}
		if app.deps.Setup.SandboxClass != state.SandboxMicroVM {
			t.Errorf("SandboxClass = %q, want %q", app.deps.Setup.SandboxClass, state.SandboxMicroVM)
		}
	})

	t.Run("choosing gVisor after staging preserves MicroVMDeployed", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = true
		app.deps.Setup.SandboxClass = state.SandboxMicroVM
		app.deps.Setup.MicroVMDeployed = true
		jumpToSandbox(app)

		pump(t, app, key("1"))
		pump(t, app, key("enter"))
		if app.mach.Current() != state.Demo {
			t.Fatalf("expected Demo step after choosing gVisor, got %v", app.mach.Current())
		}
		if app.deps.Setup.SandboxClass != state.SandboxGVisor {
			t.Errorf("SandboxClass = %q, want %q", app.deps.Setup.SandboxClass, state.SandboxGVisor)
		}
		if !app.deps.Setup.MicroVMDeployed {
			t.Error("MicroVMDeployed should stay true when switching back to gVisor after staging")
		}
	})

	t.Run("KVM probe error surfaces in view", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = false
		jumpToSandbox(app)

		pump(t, app, clusterKVMMsg{cluster: app.deps.Setup.ClusterName, err: fmt.Errorf("context deadline exceeded")})
		view := app.View()
		if !strings.Contains(view, "could not check whether cluster") || !strings.Contains(view, "context deadline exceeded") {
			t.Errorf("expected KVM probe error in view, got:\n%s", view)
		}
	})

	// pendingSandbox puts the app on a Sandbox screen whose Init started a
	// real probe. The probe command itself is never run, so its answer is
	// whatever the test pumps.
	pendingSandbox := func(t *testing.T, app *App) *sandboxScreen {
		t.Helper()
		app.deps.GCP = &gcp.Client{}
		jumpToSandbox(app)
		scr := app.cur.(*sandboxScreen)
		if scr.Init() == nil {
			t.Fatal("a live GCP client should start the KVM probe")
		}
		if !scr.kvmPending {
			t.Fatal("Init started the probe but did not mark it pending")
		}
		return scr
	}
	answer := func(app *App, ready bool, err error) tea.Msg {
		return clusterKVMMsg{cluster: app.deps.Setup.ClusterName, ready: ready, err: err}
	}
	hasHint := func(scr *sandboxScreen, k string) bool {
		for _, h := range scr.Hints() {
			if h.Key == k {
				return true
			}
		}
		return false
	}

	t.Run("dry run starts no probe and is not pending", func(t *testing.T) {
		app := testApp(t)
		scr := newSandboxScreen(app.deps)
		if scr.Init() != nil || scr.kvmPending {
			t.Fatalf("dry-run GCP client should not probe: pending=%v", scr.kvmPending)
		}
	})

	t.Run("pending probe shows checking and holds Micro-VM until it answers", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = false
		scr := pendingSandbox(t, app)

		view := app.View()
		if !strings.Contains(view, "Checking whether cluster") || strings.Contains(view, "no KVM-capable node pool yet") {
			t.Errorf("expected checking note while the probe is pending, got:\n%s", view)
		}

		// enter on Micro-VM neither stages nor claims the cluster has no KVM.
		pump(t, app, key("2"))
		pump(t, app, key("enter"))
		if scr.confirmingNoKVM || scr.comp != nil || app.mach.Current() != state.Sandbox {
			t.Fatalf("enter while checking should wait: confirming=%v staging=%v step=%v",
				scr.confirmingNoKVM, scr.comp != nil, app.mach.Current())
		}
		if hasHint(scr, "enter") {
			t.Errorf("hints offer enter while Micro-VM cannot be confirmed: %v", scr.Hints())
		}
		if view := app.View(); !strings.Contains(view, "Wait for the check to finish before selecting Micro-VM") {
			t.Errorf("expected the view to say why enter waits, got:\n%s", view)
		}

		pump(t, app, answer(app, false, nil))
		if view := app.View(); !strings.Contains(view, "no KVM-capable node pool yet") {
			t.Errorf("expected no-KVM warning once the probe answers, got:\n%s", view)
		}
		pump(t, app, key("enter"))
		if !scr.confirmingNoKVM {
			t.Fatal("expected the no-KVM confirmation once the probe says not ready")
		}
	})

	t.Run("probe answering ready lets enter stage", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = false
		pendingSandbox(t, app)

		pump(t, app, key("2"))
		pump(t, app, key("enter")) // waits
		pump(t, app, answer(app, true, nil))
		pump(t, app, key("enter"))
		if !app.deps.Setup.MicroVMActive() {
			t.Fatalf("expected enter to stage Micro-VM on a KVM-ready cluster, got %+v", app.deps.Setup)
		}
	})

	t.Run("probe error falls back to the confirmation", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = false
		scr := pendingSandbox(t, app)

		pump(t, app, key("2"))
		pump(t, app, answer(app, false, fmt.Errorf("context deadline exceeded")))
		pump(t, app, key("enter"))
		if !scr.confirmingNoKVM {
			t.Fatal("an unanswerable probe should still ask before staging")
		}
		// Nothing was verified, so the prompt must not claim workers will
		// stay Pending.
		view := app.View()
		if !strings.Contains(view, "Could not verify a KVM-capable node pool") || !strings.Contains(view, "Press [y] to stage anyway") {
			t.Errorf("expected a conditional stage-anyway prompt after a failed probe, got:\n%s", view)
		}
		if strings.Contains(view, "workers will stay Pending on this cluster") {
			t.Errorf("prompt asserts an outcome the failed probe could not check:\n%s", view)
		}
	})

	t.Run("cluster already known KVM-ready does not wait for the probe", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = true
		pendingSandbox(t, app)

		pump(t, app, key("2"))
		pump(t, app, key("enter"))
		if !app.deps.Setup.MicroVMActive() {
			t.Fatalf("expected staging without waiting on a known KVM-ready cluster, got %+v", app.deps.Setup)
		}
	})

	t.Run("probe answer for another cluster is ignored", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = false
		scr := pendingSandbox(t, app)

		pump(t, app, clusterKVMMsg{cluster: "some-other-cluster", ready: true})
		if !scr.kvmPending || app.deps.Setup.ClusterKVMReady {
			t.Fatalf("stale answer applied: pending=%v ready=%v", scr.kvmPending, app.deps.Setup.ClusterKVMReady)
		}
	})

	t.Run("KVM-ready answer clears an outstanding confirmation", func(t *testing.T) {
		// A revisit can leave a second probe in flight after the first
		// answered not-ready and the user was asked to confirm.
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = false
		jumpToSandbox(app)
		scr := app.cur.(*sandboxScreen)

		pump(t, app, key("2"))
		pump(t, app, key("enter"))
		if !scr.confirmingNoKVM {
			t.Fatal("expected the no-KVM confirmation")
		}
		pump(t, app, answer(app, true, nil))
		if scr.confirmingNoKVM || hasHint(scr, "y") {
			t.Fatalf("prompt not cleared after KVM-ready answer: confirming=%v hints=%v", scr.confirmingNoKVM, scr.Hints())
		}
		pump(t, app, key("enter"))
		if !app.deps.Setup.MicroVMActive() {
			t.Fatalf("expected enter to stage Micro-VM on a KVM-ready cluster, got %+v", app.deps.Setup)
		}
	})

	t.Run("missing host tools disables option 2 with reason", func(t *testing.T) {
		app := testApp(t)
		app.deps.Setup.ClusterKVMReady = true
		jumpToSandbox(app)

		scr := app.cur.(*sandboxScreen)
		scr.missingTools = []string{"sha256sum", "zstd"}

		view := app.View()
		if !strings.Contains(view, "unavailable on this host") || !strings.Contains(view, "missing sha256sum, zstd on PATH") {
			t.Errorf("expected missing tools note in view, got:\n%s", view)
		}

		// Pressing 2 then enter cannot select Micro-VM; it keeps gVisor and moves to Demo.
		pump(t, app, key("2"))
		pump(t, app, key("enter"))
		if app.mach.Current() != state.Demo {
			t.Fatalf("expected Demo step, got %v", app.mach.Current())
		}
		if app.deps.Setup.SandboxClass != state.SandboxGVisor {
			t.Errorf("SandboxClass = %q, want %q", app.deps.Setup.SandboxClass, state.SandboxGVisor)
		}
	})
}

// A step whose Display is a summary rather than a pasteable command must not
// wear a shell prompt; every other step keeps it.
func TestExecCompPromptOnlyForCommands(t *testing.T) {
	cmd := newExecComp(nil, execx.Spec{Display: "go run ./cmd/ate-setup deploy demo counter"}, nil, "")
	if got := cmd.view(80); !strings.Contains(got, "$ go run ./cmd/ate-setup deploy demo counter") {
		t.Errorf("a command step lost its prompt:\n%s", got)
	}
	summary := newExecComp(nil, execx.Spec{Display: "deploy demo counter-microvm", DisplayIsSummary: true}, nil, "")
	got := summary.view(80)
	if strings.Contains(got, "$ ") {
		t.Errorf("a summary step is shown as a command:\n%s", got)
	}
	if !strings.Contains(got, "deploy demo counter-microvm") {
		t.Errorf("a summary step lost its title:\n%s", got)
	}
}

// The provision screen's docker failure carries long detail and fix lines. It
// has to wrap to the screen, or the renderer cuts them at the edge and the
// fix command is lost.
func TestProvisionDockerErrorWrapsToTheScreen(t *testing.T) {
	app := testApp(t)
	provision := newProvisionScreen(app.deps)
	provision.dockerError = dockerProblem([]failedCheck{{
		name: "Docker credentials for us-west1-docker.pkg.dev",
		res: doctor.Result{
			Status: doctor.Fail,
			Detail: "docker has no credentials for us-west1-docker.pkg.dev in /home/someone/.docker/config.json; ko pushes with gcloud's, but the envoy-dataplane push would be refused",
			Fix:    "gcloud auth configure-docker us-west1-docker.pkg.dev",
		},
	}}, "r")
	const width = 80
	view := provision.View(width)
	for i, line := range strings.Split(view, "\n") {
		if lipgloss.Width(line) > width {
			t.Errorf("line %d is %d wide, past %d:\n%s", i, lipgloss.Width(line), width, line)
		}
	}
	for _, want := range []string{"the envoy-dataplane push would be refused", "gcloud auth configure-docker us-west1-docker.pkg.dev", "press [r] to check again"} {
		if !strings.Contains(flat(view), want) {
			t.Errorf("view lost %q:\n%s", want, view)
		}
	}
}

// The project step checks the default registry in the zone field's region,
// but connecting a cluster elsewhere moves it. Provision checks the final
// region's host before bootstrap starts.
func TestProvisionChecksTheClusterRegionsRegistry(t *testing.T) {
	t.Setenv("ATE_ATENET_DATAPLANE", "")
	app := testApp(t)
	app.deps.DryRun = false
	app.deps.Builder = snapshot.NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: strings.Repeat("a", 40), EnvoyDataplane: true})
	st := app.deps.Setup
	st.ProjectID, st.Zone = "acme", "us-west1-c"
	scr := newProjectScreen(app.deps)
	if got, guessed := scr.dockerRegistry(st); got != "us-west1-docker.pkg.dev/acme/ate-images" || !guessed {
		t.Fatalf("project step registry = %q, %v; want the zone field's region, guessed", got, guessed)
	}
	st.Zone = "europe-west4-a"
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho 29.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	config := t.TempDir()
	t.Setenv("DOCKER_CONFIG", config)
	provision := newProvisionScreen(app.deps)
	cmd := provision.Init()
	if !provision.checkingDocker || provision.comp.started {
		t.Fatal("bootstrap started before credential check")
	}
	if next := provision.Update(cmd()); next != nil || provision.comp.started {
		t.Fatal("missing credentials allowed bootstrap")
	}
	if !strings.Contains(provision.dockerError, "gcloud auth configure-docker europe-west4-docker.pkg.dev") || !strings.Contains(provision.dockerError, "press [r]") {
		t.Fatal(provision.dockerError)
	}
	if err := os.WriteFile(filepath.Join(config, "config.json"), []byte(`{"auths":{"europe-west4-docker.pkg.dev":{"auth":"dXNlcjpwYXNz"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	retry := provision.Update(key("r"))
	if retry == nil {
		t.Fatal("retry did not check credentials")
	}
	provision.Update(retry())
	defer provision.comp.stop()
	if !provision.comp.started || provision.dockerError != "" {
		t.Fatal("successful retry did not start bootstrap")
	}
	if !slices.Contains(provision.comp.spec.Env, "KO_DOCKER_REPO=europe-west4-docker.pkg.dev/acme/ate-images") {
		t.Fatal(provision.comp.spec.Env)
	}
	st.ImageRepo, st.ImageTag = testImageRepo, testImageTag
	prebuilt := newProvisionScreen(app.deps)
	prebuilt.Init()
	defer prebuilt.comp.stop()
	if prebuilt.checkingDocker || !prebuilt.comp.started {
		t.Fatal("prebuilt install checked Docker credentials")
	}
}

func TestProjectValidatesRepositoryBeforeCloudChecks(t *testing.T) {
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(t.TempDir(), true)

	app.deps.Setup.Track, app.deps.Setup.ProjectID = state.TrackAdvanced, "acme"
	scr := newProjectScreen(app.deps)
	for _, f := range scr.fields {
		if strings.HasPrefix(f.label, "Image registry") && f.input.Placeholder != "<region>-docker.pkg.dev/<project>/ate-images" {
			t.Errorf("registry placeholder = %q", f.input.Placeholder)
		}
	}
	scr.fields[scr.repositoryField].label = "Repository"
	scr.fields[scr.repositoryField].input.SetValue("My_Images")
	scr.submit()
	if scr.validating || scr.errText == "" || scr.focus != scr.repositoryField {
		t.Fatalf("invalid name: validating=%t, error=%q, focus=%d", scr.validating, scr.errText, scr.focus)
	}
	scr.fields[scr.repositoryField].input.SetValue("ate-images")
	scr.submit()
	if !scr.validating || scr.errText != "" {
		t.Fatalf("valid name: validating=%t, error=%q", scr.validating, scr.errText)
	}
}

func TestProvisionCanGoBackDuringDockerCheck(t *testing.T) {
	for _, press := range []tea.KeyMsg{{Type: tea.KeyRunes, Runes: []rune("b")}, {Type: tea.KeyEsc}} {
		t.Run(press.String(), func(t *testing.T) {
			app := testApp(t)
			scr := newProvisionScreen(app.deps)
			scr.checkingDocker = true
			if len(scr.Hints()) == 0 {
				t.Error("no hint for returning during the check")
			}
			cmd := scr.Update(press)
			if cmd == nil || cmd() != navBack {
				t.Fatal("cannot go back during Docker check")
			}
			next := newProvisionScreen(app.deps)
			next.checkingDocker = true
			if cmd := next.Update(provisionDockerMsg{owner: scr}); cmd != nil || next.comp.started || !next.checkingDocker {
				t.Fatal("old check result changed the new screen")
			}
		})
	}
}

// A run the images step moved to another commit fetches that commit, and the
// provision checklist says so rather than naming the pinned checkout.
func TestProvisionChecklistNamesTheSelectedCommit(t *testing.T) {
	app := testApp(t)
	app.deps.Builder = snapshot.NewBuilder(filepath.Join(t.TempDir(), "substrate-x"), true)
	app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: strings.Repeat("c", 40)})
	provision := newProvisionScreen(app.deps)
	if got := provision.comp.items[0].Label; got != "Fetch the selected substrate checkout (cccccccccccc)" {
		t.Errorf("provision fetch row = %q", got)
	}
}

// The pre-built track offers the pin's published release: upstream's release
// registry at the release tag, with the pin as the manifest commit, like the
// source track's revision. Cleared, the registry is refused rather than
// guessed.
func TestImagesScreenOffersTheReleaseAndThePin(t *testing.T) {
	app := testApp(t)
	pump(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	pump(t, app, key("enter")) // welcome → doctor
	pump(t, app, key("enter")) // doctor → images
	pump(t, app, key("enter")) // pre-built images

	scr := app.cur.(*imagesScreen)
	if scr.value(0) != snapshot.ReleaseRepo || scr.value(1) != snapshot.ReleaseVersion || scr.value(2) != snapshot.Commit {
		t.Fatalf("pre-built fields = %q, %q, %q; want %s, %s, the pin", scr.value(0), scr.value(1), scr.value(2), snapshot.ReleaseRepo, snapshot.ReleaseVersion)
	}
	if v := scr.View(120); strings.Contains(v, mismatchWarning) {
		t.Errorf("the offered release warns about its own commit:\n%s", v)
	}
	scr.fields[0].SetValue("")
	pump(t, app, key("enter"))
	pump(t, app, key("enter"))
	pump(t, app, key("enter")) // submit with the registry cleared
	if app.mach.Current() != state.Images || !strings.Contains(scr.errText, "registry is required") || scr.focus != 0 {
		t.Fatalf("an empty registry was accepted: step=%v err=%q focus=%d", app.mach.Current(), scr.errText, scr.focus)
	}
	// A mirror of the release carries the same tag, built from the same
	// commit, so the pin's commit is right for it.
	scr.errText = ""
	scr.fields[0].SetValue("registry.example.com/substrate")
	if v := scr.View(120); strings.Contains(v, mismatchWarning) {
		t.Errorf("a mirror of the release warns about the pin's commit:\n%s", v)
	}
	// Another tag with the pin's commit is the mismatch the screen warns
	// about.
	scr.fields[1].SetValue("v0.6.0")
	if v := scr.View(120); !strings.Contains(v, mismatchWarning) {
		t.Errorf("another tag with the pin's commit gave no warning:\n%s", v)
	}

	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc}) // back to the choice
	pump(t, app, key("2"))
	pump(t, app, key("enter")) // build from source
	if got := scr.value(0); got != snapshot.Commit {
		t.Errorf("source revision = %q, want the pin %s", got, snapshot.Commit)
	}
}

// mismatchWarning is the images step's warning that the offered commit may
// not be the one the given images were built from.
const mismatchWarning = "If these images were not built from it"

// The images screen is rebuilt on every entry, so the pre-built track has to
// start from what the run already holds: coming back after typing a mirror
// must not offer the release again, or enter-through would install from it.
// The same goes for the commit, which would move the builder back to the pin.
func TestImagesScreenKeepsTheTypedRegistry(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	app := testApp(t)
	st := app.deps.Setup
	st.ImageRepo, st.ImageTag = testImageRepo, testImageTag
	app.deps.Builder.UseSource(snapshot.Revision{Repo: snapshot.RepoURL, Commit: commit})

	scr := newImagesScreen(app.deps)
	scr.enterRelease()
	if scr.value(0) != testImageRepo || scr.value(1) != testImageTag || scr.value(2) != commit {
		t.Errorf("re-entered pre-built fields = %q, %q, %q; want %s, %s, %s", scr.value(0), scr.value(1), scr.value(2), testImageRepo, testImageTag, commit)
	}
}

// On the upgrade track PrepareUpgrade writes the offered registry into
// new.yaml, so a cluster installed from a mirror is offered that mirror, with
// its tag left to the user. A record of a build from source has no registry
// and gets the release.
func TestImagesScreenOffersTheRecordsRegistryOnUpgrade(t *testing.T) {
	const mirror = "us-docker.pkg.dev/acme/mirror"
	t.Setenv("ATE_RECORD_DIR", t.TempDir())

	for name, tc := range map[string]struct {
		record    string
		repo, tag string
	}{
		"mirror": {"images:\n  repo: " + mirror + "\n  tag: v0.6.0\n", mirror, ""},
		"source": {"ko:\n  dockerRepo: us-west1-docker.pkg.dev/acme/ate-images\n", snapshot.ReleaseRepo, snapshot.ReleaseVersion},
	} {
		app := testApp(t)
		st := app.deps.Setup
		st.Upgrade = true
		st.ProjectID, st.Zone, st.ClusterName = "acme", "us-west1-c", "ate-"+name
		record, err := snapshot.RecordPath(st)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(record, []byte(tc.record), 0o600); err != nil {
			t.Fatal(err)
		}

		scr := newImagesScreen(app.deps)
		scr.enterRelease()
		if scr.value(0) != tc.repo || scr.value(1) != tc.tag {
			t.Errorf("%s: upgrade pre-built fields = %q, %q; want %q, %q", name, scr.value(0), scr.value(1), tc.repo, tc.tag)
		}
	}
}

// With --substrate-root the manifests come from the user's tree, so the
// pre-built track has to say the images must match it: every field can stay
// at its default and still pair that tree with the release's images.
func TestImagesScreenSaysUnmanagedImagesMustMatchTheTree(t *testing.T) {
	app := testApp(t) // testApp's builder is an unmanaged root
	scr := newImagesScreen(app.deps)
	scr.enterRelease()
	if v := scr.View(120); !strings.Contains(v, "the images have to have been built from that tree") {
		t.Errorf("the unmanaged-root note does not say the images must match it:\n%s", v)
	}
}

// The guard panel's cleanup command is meant to be copied. Word wrapping broke
// quoted values at their hyphens and indented the continuation, so the copied
// command no longer ran; it is broken at flags instead, with continuations.
func TestShellLinesKeepTheCommandRunnable(t *testing.T) {
	cleanup := snapshot.CleanupCommand("my-substrate-project", "substrate-installed-cluster", "us-west1-c", "", snapshot.CleanupComplete)
	// The completion screen's Next steps at 80 columns (39 columns of
	// text): the head of the second command is wider than the panel, and
	// the first carries a comment. Before, the panel re-wrapped the head and
	// a copied first line ran without -a's value.
	install := "go install ./cmd/kubectl-ate    # run inside your substrate checkout"
	create := "kubectl ate create actor my-counter-1 -a ate-demo-counter --template counter"
	// The managed tree's install clones upstream into a temp dir first; its
	// URL and commit are single words wider than 39 columns, which is
	// allowed, but nothing else may be: a unit that fit only without the
	// continuation indent used to come out two columns too wide.
	managed := snapshot.NewBuilder(t.TempDir(), true).KubectlAteInstall()
	for _, tc := range []struct {
		command string
		widths  []int
	}{
		{cleanup, []int{36, 50, 80, 200}},
		{install, []int{39, 69}},
		{create, []int{39, 69}},
		{managed, []int{39, 69}},
	} {
		for _, width := range tc.widths {
			lines := shellLines(tc.command, width)
			for _, line := range lines {
				// A single word wider than the panel is allowed its own line.
				if lipgloss.Width(line) > width && len(strings.Fields(strings.TrimSuffix(line, " \\"))) > 1 {
					t.Errorf("width %d: line %q is wider than the panel", width, line)
				}
				if strings.Count(line, "'")%2 != 0 {
					t.Errorf("width %d: line %q breaks inside a quoted value", width, line)
				}
				if strings.HasSuffix(strings.TrimSuffix(line, " \\"), " -a") {
					t.Errorf("width %d: line %q separates -a from its value", width, line)
				}
			}
			want := tc.command
			if i := strings.Index(tc.command, " #"); i >= 0 {
				// The comment moves to a line of its own, above the command.
				if lines[0] != strings.TrimSpace(tc.command[i:]) {
					t.Errorf("width %d: first line %q, want the comment on its own", width, lines[0])
				}
				lines, want = lines[1:], strings.TrimSpace(tc.command[:i])
			}
			joined := strings.Join(lines, "\n")
			if got := strings.Join(strings.Fields(strings.ReplaceAll(joined, " \\\n", " ")), " "); got != want {
				t.Errorf("width %d: rejoined command = %q, want %q", width, got, want)
			}
		}
	}
}

// The guard and the teardown prompt behind it are clamped from the bottom
// at ordinary terminal sizes, and what used to be clamped away was the part
// that mattered: at 110×26 the guard's second remedy and at 80×24 every
// remedy, and the teardown prompt's "type the name" line and input, so the
// name was typed blind. Both have to show within the rows those sizes
// leave; the teardown prompt is the destructive dialog, so its name prompt
// and the list of what goes must survive too.
func TestGuardRemediesSurviveSmallTerminals(t *testing.T) {
	for _, size := range [][2]int{{110, 26}, {80, 24}} {
		app := testApp(t)
		press := pressToCluster(t, app)
		pump(t, app, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		press("5", "enter") // substrate-installed: the reinstall guard
		view := flat(app.View())
		for _, want := range []string{"Supported paths forward", "Upgrade it", "[t] deletes Substrate on this cluster"} {
			if !strings.Contains(view, want) {
				t.Errorf("at %dx%d the guard lost %q:\n%s", size[0], size[1], want, app.View())
			}
		}
		press("t") // the teardown prompt
		view = flat(app.View())
		for _, want := range []string{"Type substrate-installed to confirm", "every actor", "ActorTemplate, atespace, and WorkerPool", "database volume"} {
			if !strings.Contains(view, want) {
				t.Errorf("at %dx%d the teardown prompt lost %q:\n%s", size[0], size[1], want, app.View())
			}
		}
	}
}

// At 80 columns the reinstall guard's keys overflowed the hint bar even with
// the tight separator, and the terminal cut off the last ones. The bar has to
// fit and keep the screen's own keys and the way out.
func TestHintBarFitsTheGuardAt80Columns(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	pump(t, app, tea.WindowSizeMsg{Width: 80, Height: 24})
	press("5", "enter") // substrate-installed: the reinstall guard
	lines := strings.Split(app.View(), "\n")
	bar := lines[len(lines)-1]
	// Every line of the view counts: lines are padded to the widest, so one
	// that overflows (the subtitle once did) widens the bar too.
	if w := lipgloss.Width(bar); w > 80 {
		t.Errorf("hint bar is %d wide at 80 columns: %q", w, bar)
	}
	for _, k := range []string{"[t]", "[r]", "[esc]", "[ctrl+c]"} {
		if !strings.Contains(bar, k) {
			t.Errorf("hint bar lost %s: %q", k, bar)
		}
	}
}

// The reinstall guard is a panel about one cluster, like the readiness
// confirmation: while it is open the list shrinks to that cluster's row so
// the panel gets the terminal's height, and the panel does not repeat the
// bottom bar's keys with its own wording. Exiting on it leaves the cleanup
// commands in the terminal, where they can be copied without panel borders:
// the exit summary's two options, cluster-scoped first and the complete
// teardown as the alternative, worded the same way (not as a second step).
func TestGuardShowsOnlyItsClusterAndLeavesTheCleanupCommand(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	press("5", "enter") // substrate-installed: the reinstall guard
	scr := app.cur.(*clusterScreen)
	if scr.mode != "installed" {
		t.Fatalf("mode = %q, want installed", scr.mode)
	}
	view := flat(scr.View(110))
	for _, other := range []string{"substrate-poc", "legacy-prod", "Create a new cluster"} {
		if strings.Contains(view, other) {
			t.Errorf("the guard still lists %s:\n%s", other, view)
		}
	}
	if !strings.Contains(view, "[5] substrate-installed") {
		t.Errorf("the guard lost its own cluster's row:\n%s", view)
	}
	if strings.Contains(view, "tear down here") {
		t.Errorf("the guard panel repeats the keys:\n%s", view)
	}
	// The guard cannot tell who created the cluster, so it leads with the
	// teardown that keeps it: the control plane's delete, then the
	// --keep-cluster cleanup. The two that delete the cluster follow, each
	// saying that the cluster's workloads go with it (#150).
	notes := app.ExitNotes()
	if len(notes) != 4 {
		t.Fatalf("exit notes on the guard = %+v, want the control plane's teardown, then the keep-cluster, cluster-scoped and complete cleanups", notes)
	}
	if !strings.Contains(notes[0].Command, "ate-setup delete ate-system") || !strings.Contains(notes[0].Command, "CLUSTER_NAME='substrate-installed'") || !strings.Contains(notes[0].Command, "CLUSTER_LOCATION='us-west1-c'") {
		t.Errorf("exit note 1 does not delete the found cluster's control plane: %s", notes[0].Command)
	}
	if lead := strings.Join(notes[0].Lead, " "); !strings.HasPrefix(lead, "Cluster substrate-installed already runs Substrate.") || !strings.Contains(lead, "keep the cluster") {
		t.Errorf("exit note 1's lead = %q, want the guard's verdict and the keep-the-cluster teardown", lead)
	}
	cleanups := notes[1:]
	for i, n := range cleanups {
		for _, want := range []string{"./tools/cleanup-gcp", "--cluster 'substrate-installed'", "--location 'us-west1-c'", "--bucket <snapshot-bucket>"} {
			if !strings.Contains(n.Command, want) {
				t.Errorf("cleanup note %d's command lacks %q: %s", i+1, want, n.Command)
			}
		}
		if strings.Contains(n.Command, "--delete-repository") {
			t.Errorf("cleanup note %d deletes an image repository this run did not provision: %s", i+1, n.Command)
		}
	}
	for i, flag := range []string{" --keep-cluster", " --cluster-scoped", ""} {
		cmd := cleanups[i].Command
		if flag != "" && !strings.HasSuffix(cmd, flag) || flag == "" && (strings.Contains(cmd, "--keep-cluster") || strings.Contains(cmd, "--cluster-scoped")) {
			t.Errorf("cleanup note %d = %q, want the keep-cluster, cluster-scoped and complete cleanups in that order", i+1, cmd)
		}
	}
	clusterScoped, complete := snapshot.CleanupLeads("substrate-installed", false, false)
	if lead, want := strings.Join(cleanups[0].Lead, " "), strings.Join(snapshot.KeepClusterLead("substrate-installed", false), " "); lead != want {
		t.Errorf("keep-cluster note's lead = %q, want %q", lead, want)
	}
	if lead := strings.Join(cleanups[1].Lead, " "); !strings.HasSuffix(lead, strings.Join(clusterScoped, " ")) {
		t.Errorf("cluster-scoped note's lead = %q, want the summary's cluster-scoped option", lead)
	}
	if lead := strings.Join(cleanups[2].Lead, " "); lead != strings.Join(complete, " ") {
		t.Errorf("complete note's lead = %q, want the summary's complete-teardown option", lead)
	}
	for i, n := range cleanups[1:] {
		if lead := strings.Join(n.Lead, " "); !strings.Contains(lead, "deletes cluster substrate-installed and every workload on it") || strings.Contains(lead, "safe") {
			t.Errorf("cluster-deleting note %d's lead = %q, want it to say the cluster and its workloads go", i+1, lead)
		}
	}
	if !strings.Contains(cleanups[2].Trail, "--bucket") {
		t.Errorf("the last note's trail = %q, want the --bucket placeholder explained", cleanups[2].Trail)
	}
	pump(t, app, tea.KeyMsg{Type: tea.KeyEsc}) // back to the list
	if notes := app.ExitNotes(); len(notes) != 0 {
		t.Errorf("exit notes off the guard = %+v, want none", notes)
	}
}

// manyClusters is a project busy enough to overflow the list at 80×24: 25
// clusters, none of them ready, so the create row is [26] and no background
// probe runs.
func manyClusters(t *testing.T) []gcp.Cluster {
	t.Helper()
	base, err := (&gcp.Client{DryRun: true}).ListClusters(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(base, func(c gcp.Cluster) bool { return !c.SubstrateReady() })
	if i < 0 {
		t.Fatal("the dry-run list has no cluster below the floor")
	}
	var many []gcp.Cluster
	for n := 1; n <= 25; n++ {
		c := base[i]
		c.Name = fmt.Sprintf("cluster-%02d", n)
		many = append(many, c)
	}
	return many
}

// A busy project at 80×24 (#110): 26 rows in a body of 19. The list scrolls
// with the cursor and says how many rows are out of view, the note under it
// keeps its rows, and the create row — [26], past the digit keys and the
// window — is one key away and visible when selected, with the name prompt
// under it.
func TestClusterListScrollsToTheCursorAt80x24(t *testing.T) {
	app := testApp(t)
	press := pressToCluster(t, app)
	scr := app.cur.(*clusterScreen)
	pump(t, app, clustersMsg{owner: scr, clusters: manyClusters(t)})
	pump(t, app, tea.WindowSizeMsg{Width: 80, Height: 24})
	press("g")
	for i := 0; i <= 25; i++ {
		if scr.cursor != i {
			t.Fatalf("cursor = %d, want %d", scr.cursor, i)
		}
		frame := app.View()
		if want := fmt.Sprintf("[%d]", i+1); !strings.Contains(frame, want) {
			t.Errorf("cursor on row %s: the frame does not show it:\n%s", want, frame)
		}
		if !strings.Contains(frame, " more") {
			t.Errorf("cursor on row %d: nothing says rows are out of view:\n%s", i+1, frame)
		}
		if !strings.Contains(frame, "Substrate needs") {
			t.Errorf("cursor on row %d: the list ran over the note under it:\n%s", i+1, frame)
		}
		press("j")
	}
	if frame := app.View(); !strings.Contains(frame, "[26]") || !strings.Contains(frame, "Create a new cluster") {
		t.Errorf("the create row is selected and not shown:\n%s", frame)
	}

	press("g")
	if scr.cursor != 0 {
		t.Errorf("after g: cursor = %d, want 0", scr.cursor)
	}
	press("G")
	if scr.cursor != 25 {
		t.Errorf("after G: cursor = %d, want the create row", scr.cursor)
	}
	pump(t, app, tea.KeyMsg{Type: tea.KeyHome})
	if scr.cursor != 0 {
		t.Errorf("after home: cursor = %d, want 0", scr.cursor)
	}
	pump(t, app, tea.KeyMsg{Type: tea.KeyEnd})
	if scr.cursor != 25 {
		t.Errorf("after end: cursor = %d, want the create row", scr.cursor)
	}
	press("enter")
	if scr.mode != "name" {
		t.Fatalf("mode = %q, want name", scr.mode)
	}
	frame := app.View()
	for _, want := range []string{"[26]", "New cluster name", "↑ "} {
		if !strings.Contains(frame, want) {
			t.Errorf("the name prompt frame lacks %q:\n%s", want, frame)
		}
	}
}

// Without a height the list is whole, as the screen tests render it; with
// one the window holds the cursor, uses every line it has — a marker on
// each side with hidden rows, the list on the rest — and shows the whole
// list when it fits.
func TestListWindowKeepsTheCursorAndFillsTheLines(t *testing.T) {
	const total = 26
	for avail := 1; avail <= 30; avail++ {
		for cursor := 0; cursor < total; cursor++ {
			top, size := listWindow(total, cursor, avail)
			if cursor < top || cursor >= top+size {
				t.Errorf("avail %d: cursor %d is outside rows %d..%d", avail, cursor, top, top+size-1)
			}
			lines := size
			if top > 0 {
				lines++
			}
			if top+size < total {
				lines++
			}
			switch {
			case total <= avail && (top != 0 || size != total):
				t.Errorf("avail %d: %d rows fit, got rows %d..%d", avail, total, top, top+size-1)
			case total > avail && avail > 2 && lines != avail:
				t.Errorf("avail %d cursor %d: rows %d..%d take %d lines", avail, cursor, top, top+size-1, lines)
			}
		}
	}
	if top, size := listWindow(total, 13, 0); top != 0 || size != total {
		t.Errorf("no limit: rows %d..%d, want them all", top, top+size-1)
	}
	s, _, _ := drivenClusterScreen(t)
	if whole := flat(s.View(110)); !strings.Contains(whole, "[1]") || !strings.Contains(whole, "Create a new cluster") {
		t.Errorf("View without a height does not show the whole list:\n%s", whole)
	}
}

// `make run` has no demo step; `make run-demo` ends with it. Both set the
// ingress allowlist right before the control plane is turned on.
func TestRunAndRunDemoFlows(t *testing.T) {
	if slices.Contains(state.Order, state.Demo) {
		t.Errorf("make run's flow has a demo step: %v", state.Order)
	}
	if !slices.Contains(state.DemoOrder, state.Demo) {
		t.Errorf("make run-demo's flow has no demo step: %v", state.DemoOrder)
	}
	for _, order := range [][]state.Step{state.Order, state.DemoOrder} {
		i := slices.Index(order, state.IngressClients)
		if i < 0 || order[i+1] != state.ControlPlane {
			t.Errorf("IngressClients must come right before ControlPlane: %v", order)
		}
	}
	deps := &Deps{Setup: state.NewSetup(), Builder: snapshot.NewBuilder(t.TempDir(), false)}
	deps.Setup.DemoMode = true
	if got := NewApp(deps).mach.Order(); !slices.Equal(got, state.DemoOrder) {
		t.Errorf("a demo run starts on %v, want DemoOrder", got)
	}
}

// `make run`: the step asks for client IDs, prefilled from an exported
// ATE_INGRESS_ALLOWED_SPIFFE_IDS, refuses an empty or malformed list, and
// what is entered replaces the exported value.
func TestIngressStepAsksForClientIDs(t *testing.T) {
	const exported = "spiffe://cluster.local/ns/old/sa/default"
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", exported)
	deps := &Deps{Setup: state.NewSetup(), Builder: snapshot.NewBuilder(t.TempDir(), false)}
	scr := newIngressScreen(deps)
	scr.Init()
	if got := scr.field.Value(); got != exported {
		t.Errorf("field = %q, want it prefilled with %q", got, exported)
	}
	if view := flat(scr.View(120)); !strings.Contains(view, "Prefilled from your exported ATE_INGRESS_ALLOWED_SPIFFE_IDS") {
		t.Errorf("the step does not say it was prefilled:\n%s", view)
	}

	scr.field.SetValue("")
	if cmd := scr.Update(key("enter")); cmd != nil || !strings.Contains(scr.errText, "at least one") {
		t.Errorf("an empty allowlist was accepted: err=%q", scr.errText)
	}
	scr.field.SetValue("not-a-spiffe-id")
	if cmd := scr.Update(key("enter")); cmd != nil || !strings.Contains(scr.errText, "not a SPIFFE ID") {
		t.Errorf("a malformed ID was accepted: err=%q", scr.errText)
	}
	scr.field.SetValue(testClientID)
	if cmd := scr.Update(key("enter")); cmd == nil {
		t.Fatal("a valid ID did not advance")
	}
	if !slices.Equal(deps.Setup.IngressAllowedSPIFFEIDs, []string{testClientID}) {
		t.Errorf("allowlist = %v, want only the entered ID, not merged with %s", deps.Setup.IngressAllowedSPIFFEIDs, exported)
	}
}

// `make run-demo`: the step shows the demo drivers' IDs read-only, says they
// are exported on the user's behalf, and warns when that replaces an exported
// ATE_INGRESS_ALLOWED_SPIFFE_IDS.
func TestIngressStepOnADemoRun(t *testing.T) {
	deps := &Deps{Setup: state.NewSetup(), Builder: snapshot.NewBuilder(t.TempDir(), false)}
	deps.Setup.DemoMode = true
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", "")
	scr := newIngressScreen(deps)
	view := flat(scr.View(120))
	for _, want := range append([]string{"exported as ATE_INGRESS_ALLOWED_SPIFFE_IDS on your behalf"}, snapshot.DemoClientSPIFFEIDs...) {
		if !strings.Contains(view, want) {
			t.Errorf("demo step lacks %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "is replaced for this run") {
		t.Errorf("warned about an exported value that is not there:\n%s", view)
	}

	const exported = "spiffe://cluster.local/ns/old/sa/default"
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", exported)
	if view := flat(scr.View(120)); !strings.Contains(view, exported) || !strings.Contains(view, "is replaced for this run") {
		t.Errorf("no warning that the exported value is replaced:\n%s", view)
	}
	if cmd := scr.Update(key("enter")); cmd == nil {
		t.Fatal("enter did not advance the demo step")
	}
	if !slices.Equal(deps.Setup.IngressAllowedSPIFFEIDs, snapshot.DemoClientSPIFFEIDs) {
		t.Errorf("allowlist = %v, want only the demo drivers", deps.Setup.IngressAllowedSPIFFEIDs)
	}
}

// A run without atenet-router has no allowlist to ask for: the step names
// the variable that skips the router, takes no text, leaves the allowlist empty,
// and warns when an exported ATE_INGRESS_ALLOWED_SPIFFE_IDS is not used.
func TestIngressStepOnARouterSkip(t *testing.T) {
	deps := &Deps{Setup: state.NewSetup(), Builder: snapshot.NewBuilder(t.TempDir(), false)}
	deps.Setup.NoAtenetRouter = true
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", "")
	scr := newIngressScreen(deps)
	view := flat(scr.View(120))
	for _, want := range []string{snapshot.NoAtenetRouterEnv + " is set", "no ingress router", "Press [enter] to continue"} {
		if !strings.Contains(view, want) {
			t.Errorf("router-skip step lacks %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "is not used for this run") {
		t.Errorf("warned about an exported value that is not there:\n%s", view)
	}
	if scr.CapturesText() {
		t.Error("the router-skip step captures text, but has no field")
	}

	const exported = "spiffe://cluster.local/ns/old/sa/default"
	t.Setenv("ATE_INGRESS_ALLOWED_SPIFFE_IDS", exported)
	if view := flat(scr.View(120)); !strings.Contains(view, exported) || !strings.Contains(view, "is not used for this run") {
		t.Errorf("no warning that the exported value is not used:\n%s", view)
	}
	if cmd := scr.Update(key("enter")); cmd == nil {
		t.Fatal("enter did not advance the router-skip step")
	}
	if got := deps.Setup.IngressAllowedSPIFFEIDs; len(got) != 0 {
		t.Errorf("allowlist = %v, want it empty without the router", got)
	}
}

// The advanced track's system node switch is on by default, and anything but
// yes or no is refused rather than read as one of them.
func TestSeparateSystemNodesField(t *testing.T) {
	for v, shared := range map[string]bool{"": false, "yes": false, "NO": true, " no ": true} {
		f := separateSystemNodesField(false)
		if p := f.check(v); p != "" {
			t.Errorf("check(%q) = %q, want accepted", v, p)
		}
		st := state.NewSetup()
		f.set(st, v)
		if st.SharedSystemNodes != shared {
			t.Errorf("set(%q): SharedSystemNodes = %v, want %v", v, st.SharedSystemNodes, shared)
		}
	}
	if f := separateSystemNodesField(false); f.check("maybe") == "" {
		t.Error(`check("maybe") accepted`)
	}
	if got := separateSystemNodesField(true).input.Value(); got != "no" {
		t.Errorf("field for shared nodes shows %q, want no", got)
	}
}

// filestoreFailRunner fails the Filestore step the way the v1.0.0-rc.1 run
// did (#114): the API check finds the overlay written against v1alpha1.
type filestoreFailRunner struct{ inner execx.Runner }

func (r filestoreFailRunner) Start(ctx context.Context, spec execx.Spec) <-chan execx.Event {
	if spec.Label != "deploy filestore csi driver" {
		return r.inner.Start(ctx, spec)
	}
	ch := make(chan execx.Event, 4)
	ch <- execx.Event{Line: "Cloning into 'gcp-filestore-csi-driver'..."}
	ch <- execx.Event{Line: snapshot.FilestoreAPICheckLine + " (ate.dev/v1alpha1)..."}
	ch <- execx.Event{Line: "error: the Filestore overlay's CSIDriverConfig is written against ate.dev/v1alpha1, but this cluster serves csidriverconfigs.ate.dev as: v1", Stderr: true}
	ch <- execx.Event{Done: true, Err: errors.New("exit status 1")}
	close(ch)
	return ch
}

// A Filestore run that fails and is skipped from the failure is not one that
// was skipped outright: it may have changed things. The Setup records the
// difference, the completion panel says "failed", and a later run that
// succeeds clears it (#114).
func TestFilestoreSkippedAfterAFailureIsReportedAsFailed(t *testing.T) {
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  filestoreFailRunner{inner: execx.DryRun{Delay: time.Millisecond}},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), false),
	}
	deps.Setup.ProjectID, deps.Setup.ClusterName = "acme", "prod"
	var scr *filestoreScreen
	drive := func(first tea.Msg) {
		queue := []tea.Msg{first}
		for steps := 0; len(queue) > 0; steps++ {
			if steps > 1000 {
				t.Fatal("the Filestore screen did not converge")
			}
			msg := queue[0]
			queue = append(queue[1:], runCmd(scr.Update(msg))...)
		}
	}

	scr = newFilestoreScreen(deps)
	drive(key("enter")) // [1] install
	if scr.comp == nil || scr.comp.failed == nil {
		t.Fatal("the run should have failed")
	}
	if deps.Setup.FilestoreCSIFailed || deps.Setup.FilestoreCSIDeployed {
		t.Fatal("nothing is recorded before the user decides what to do about the failure")
	}
	if scr.Update(key("s")) == nil {
		t.Fatal("[s] after a failure should move on")
	}
	if !deps.Setup.FilestoreCSIFailed || deps.Setup.FilestoreCSIDeployed {
		t.Errorf("skip after failure: failed=%v deployed=%v", deps.Setup.FilestoreCSIFailed, deps.Setup.FilestoreCSIDeployed)
	}
	if got := FilestoreSummary(deps.Setup); !strings.HasPrefix(got, "failed") {
		t.Errorf("FilestoreSummary = %q, want it to lead with failed", got)
	}
	if view := flat(newCompleteScreen(deps).View(120)); !strings.Contains(view, "filestore failed") || strings.Contains(view, "filestore skipped") {
		t.Errorf("the completion panel should say the Filestore step failed:\n%s", view)
	}

	deps.Runner = execx.DryRun{Delay: time.Millisecond}
	scr = newFilestoreScreen(deps)
	drive(key("enter"))
	if !scr.comp.ok() {
		t.Fatalf("the dry-run install should succeed: %v", scr.comp.failed)
	}
	scr.Update(key("enter"))
	if deps.Setup.FilestoreCSIFailed || !deps.Setup.FilestoreCSIDeployed {
		t.Errorf("after a run that succeeded: failed=%v deployed=%v", deps.Setup.FilestoreCSIFailed, deps.Setup.FilestoreCSIDeployed)
	}
	if got := FilestoreSummary(deps.Setup); got != "installed" {
		t.Errorf("FilestoreSummary after an install = %q", got)
	}
	if got := FilestoreSummary(state.NewSetup()); got != "skipped" {
		t.Errorf("FilestoreSummary of a step never run = %q", got)
	}
}

// On the v1.1 pin (where CSIDriverConfig was removed), the Filestore screen
// defaults to Skip with a warning, and a pre-check stop that emits
// FilestoreNothingChangedLine is recorded as a clean skip rather than a
// partial-apply failure.
func TestFilestoreScreenDefaultsToSkipOnV11AndCleanPreCheckStop(t *testing.T) {
	t.Setenv("ATE_PREVIEW", "")
	deps := &Deps{
		Setup:   state.NewSetup(),
		Runner:  execx.DryRun{Delay: time.Millisecond},
		GCP:     &gcp.Client{DryRun: true},
		Builder: snapshot.NewBuilder(t.TempDir(), true),
	}
	deps.Setup.ProjectID, deps.Setup.ClusterName = "acme", "prod"
	deps.Setup.ImageRepo, deps.Setup.ImageTag = snapshot.ReleaseRepo, snapshot.ReleaseVersion

	scr := newFilestoreScreen(deps)
	if scr.cursor != 1 {
		t.Fatalf("cursor on v1.1 without ATE_PREVIEW = %d, want 1 (Skip)", scr.cursor)
	}
	if view := scr.View(100); !strings.Contains(view, "ATE_PREVIEW=ExternalVolumes") || !strings.Contains(view, "This will disable the managed Filestore CSI driver if enabled.") {
		t.Errorf("Filestore view on v1.1 without ATE_PREVIEW missing ExternalVolumes warning or managed-driver note:\n%s", view)
	}

	// With ATE_PREVIEW=ExternalVolumes, cursor defaults to Install (0) with no preview warning.
	t.Run("ExternalVolumes enabled defaults to Install", func(t *testing.T) {
		t.Setenv("ATE_PREVIEW", "ExternalVolumes")
		scrEnabled := newFilestoreScreen(deps)
		if scrEnabled.cursor != 0 {
			t.Fatalf("cursor on v1.1 with ATE_PREVIEW=ExternalVolumes = %d, want 0 (Install)", scrEnabled.cursor)
		}
		if view := scrEnabled.View(100); strings.Contains(view, "ATE_PREVIEW=ExternalVolumes") {
			t.Errorf("Filestore view with ATE_PREVIEW=ExternalVolumes should not show preview warning:\n%s", view)
		}
	})

	// Simulate choosing [1] Install and hitting a clean pre-check stop.
	scr.Update(key("1"))
	scr.Update(key("enter"))
	scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: snapshot.FilestoreNothingChangedLine, Stderr: true}})
	scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("exit status 1")}})
	if scr.Update(key("s")) == nil {
		t.Fatal("[s] after pre-check stop should move on")
	}
	if deps.Setup.FilestoreCSIFailed || deps.Setup.FilestoreCSIDeployed {
		t.Errorf("skip after clean pre-check stop: failed=%v deployed=%v, want both false", deps.Setup.FilestoreCSIFailed, deps.Setup.FilestoreCSIDeployed)
	}

	// On an existing cluster with the managed addon on, both the ExternalVolumes
	// warning and the managed-addon warning / skip label must be shown.
	deps.Setup.ClusterIsNew = false
	deps.Setup.ClusterFilestoreAddon = true
	scrAddon := newFilestoreScreen(deps)
	viewAddon := scrAddon.View(100)
	for _, want := range []string{"ExternalVolumes", "managed Filestore CSI driver is on", "keep GKE's managed Filestore CSI driver"} {
		if !strings.Contains(viewAddon, want) {
			t.Errorf("Filestore view on v1.1 + managed addon missing %q:\n%s", want, viewAddon)
		}
	}

	// Sticky side-effect tracking: if run 1 fails past the pre-check and a
	// retry hits a clean pre-check stop, skipping must still record
	// FilestoreCSIFailed so cleanup mentions the Filestore service account.
	scrSticky := newFilestoreScreen(deps)
	scrSticky.Update(key("1"))
	scrSticky.Update(key("enter"))
	scrSticky.Update(execEvMsg{owner: scrSticky.comp, ev: execx.Event{Done: true, Err: errors.New("deploy.sh failed")}})
	scrSticky.Update(key("r"))
	scrSticky.Update(execEvMsg{owner: scrSticky.comp, ev: execx.Event{Line: snapshot.FilestoreNothingChangedLine, Stderr: true}})
	scrSticky.Update(execEvMsg{owner: scrSticky.comp, ev: execx.Event{Done: true, Err: errors.New("transient kubectl error")}})
	if scrSticky.Update(key("s")) == nil {
		t.Fatal("[s] after retry pre-check stop should move on")
	}
	if !deps.Setup.FilestoreCSIFailed {
		t.Fatal("skip after earlier mid-deploy failure + retry pre-check stop lost FilestoreCSIFailed")
	}

	// Re-entering after an earlier successful deploy: choosing Install resets
	// FilestoreCSIDeployed, so hitting a pre-check stop and skipping must still
	// record FilestoreCSIFailed rather than dropping the Filestore SA from cleanup.
	deps.Setup.FilestoreCSIDeployed = true
	deps.Setup.FilestoreCSIFailed = false
	scrRedeploy := newFilestoreScreen(deps)
	scrRedeploy.Update(key("1"))
	scrRedeploy.Update(key("enter"))
	scrRedeploy.Update(execEvMsg{owner: scrRedeploy.comp, ev: execx.Event{Line: snapshot.FilestoreNothingChangedLine, Stderr: true}})
	scrRedeploy.Update(execEvMsg{owner: scrRedeploy.comp, ev: execx.Event{Done: true, Err: errors.New("transient kubectl error")}})
	if scrRedeploy.Skip() == nil {
		t.Fatal("Skip() after failed rerun should advance")
	}
	if !deps.Setup.FilestoreCSIFailed {
		t.Fatal("skip after prior successful deploy + rerun pre-check stop lost FilestoreCSIFailed")
	}

	// /skip (via Skip()) must not skip while the deploy command is still running.
	// Leaving via /back (Stop()) during the read-only phase (before pre-check
	// passes) must NOT mark FilestoreCSIFailed; leaving once past pre-check
	// (or after a failure past pre-check without pressing s) MUST mark it.
	deps.Setup.FilestoreCSIDeployed = false
	deps.Setup.FilestoreCSIFailed = false
	scrReadOnly := newFilestoreScreen(deps)
	scrReadOnly.Update(key("1"))
	scrReadOnly.Update(key("enter"))
	scrReadOnly.Update(execEvMsg{owner: scrReadOnly.comp, ev: execx.Event{Line: "Fetching Filestore CSI driver overlay (b6aaee9)..."}})
	if scrReadOnly.Skip() != nil {
		t.Fatal("Skip() must not advance while Filestore deploy is running")
	}
	scrReadOnly.Stop()
	if deps.Setup.FilestoreCSIFailed {
		t.Fatal("Stop() during read-only fetch/pre-check should not mark FilestoreCSIFailed")
	}

	scrRunning := newFilestoreScreen(deps)
	scrRunning.Update(key("1"))
	scrRunning.Update(key("enter"))
	scrRunning.Update(execEvMsg{owner: scrRunning.comp, ev: execx.Event{Line: snapshot.FilestoreAddonOffLine}})
	scrRunning.Stop()
	if !deps.Setup.FilestoreCSIFailed {
		t.Fatal("Stop() while Filestore deploy is running past pre-check should mark FilestoreCSIFailed")
	}

	deps.Setup.FilestoreCSIDeployed = false
	deps.Setup.FilestoreCSIFailed = false
	scrFailedLeave := newFilestoreScreen(deps)
	scrFailedLeave.Update(key("1"))
	scrFailedLeave.Update(key("enter"))
	scrFailedLeave.Update(execEvMsg{owner: scrFailedLeave.comp, ev: execx.Event{Done: true, Err: errors.New("deploy.sh failed")}})
	scrFailedLeave.Stop()
	if !deps.Setup.FilestoreCSIFailed {
		t.Fatal("Stop() after mid-deploy failure without pressing s should mark FilestoreCSIFailed")
	}

	// Upgrade plan screen blocks non-release prebuilt tags on a v1.1+ tree and
	// warns v1.0.x -> v1.1+ upgrades about migrating to CsiDriver + ExternalVolumeClass.
	upDeps := &Deps{
		Setup:      state.NewSetup(),
		Runner:     execx.DryRun{Delay: time.Millisecond},
		GCP:        &gcp.Client{DryRun: true},
		Builder:    snapshot.NewBuilder(t.TempDir(), true),
		UpgradeDir: t.TempDir(),
	}
	upDeps.Setup.ProjectID, upDeps.Setup.ClusterName, upDeps.Setup.Zone = "acme", "prod", "us-west1-c"
	upDeps.Setup.InstalledVersion = "v1.0.0"
	upDeps.Setup.InstalledCommit = strings.Repeat("a", 40)
	upDeps.Setup.ImageRepo, upDeps.Setup.ImageTag = snapshot.ReleaseRepo, "latest"
	blockedPlan := newUpgradePlanScreen(upDeps)
	if blockedPlan.blocked == "" {
		t.Fatal("expected prebuilt v1.1+ tree with tag \"latest\" to be blocked on upgrade plan screen")
	}
	upDeps.Setup.ImageTag = snapshot.ReleaseVersion
	okPlan := newUpgradePlanScreen(upDeps)
	if okPlan.blocked != "" {
		t.Fatalf("unexpected block for v1.0.0 -> %s: %s", snapshot.ReleaseVersion, okPlan.blocked)
	}
	okPlan.Update(execEvMsg{owner: okPlan.fetch, ev: execx.Event{Done: true}})
	if view := okPlan.View(120); !strings.Contains(view, "ExternalVolumeClass") || !strings.Contains(view, "ExternalVolumes") {
		t.Errorf("upgrade plan view for v1.0.0 -> v1.1+ missing Filestore upgrade guidance:\n%s", view)
	}
}

// The upgrade hand-over outgrew one panel line once it exported the
// kubeconfig. Wider than the panel it breaks at its && joins, every line but
// the last ending in the && that continues it, so the lines paste as the one
// command; narrower, it stays whole.
func TestHandOverLinesBreakAtTheJoins(t *testing.T) {
	line := "cd ~/ate-upgrade/new && export KUBECONFIG=~/ate-upgrade/kubeconfig && export NEW_RELEASE=v0.6.1 && unset VERSION"
	if got := handOverLines(line, 120); got != line {
		t.Errorf("a line that fits was changed:\n%s", got)
	}
	got := handOverLines(line, 72)
	if want := "cd ~/ate-upgrade/new && export KUBECONFIG=~/ate-upgrade/kubeconfig &&\n  export NEW_RELEASE=v0.6.1 && unset VERSION"; got != want {
		t.Errorf("at 72 columns got\n%s\nwant\n%s", got, want)
	}
	for width := 30; width <= 120; width++ {
		lines := strings.Split(handOverLines(line, width), "\n")
		for i, l := range lines {
			if lipgloss.Width(l) > width && strings.Contains(l, " && ") {
				t.Errorf("width %d: line %d is %d wide and could have been broken: %q", width, i, lipgloss.Width(l), l)
			}
			if i < len(lines)-1 && !strings.HasSuffix(l, " &&") {
				t.Errorf("width %d: line %d does not continue with &&: %q", width, i, l)
			}
		}
		if joined := strings.ReplaceAll(strings.Join(lines, "\n"), " &&\n  ", " && "); joined != line {
			t.Errorf("width %d: the lines do not paste back to the command:\n%s", width, joined)
		}
	}
}

// Bootstrap logs whether it created the Artifact Registry repository or found
// it already there. The provision screen records that on Setup and rewords the
// checklist row when the repository already existed (#166). Retrying after
// Step 2 created the repository keeps it recorded as created, while switching
// to a different repository that already existed does not inherit that state.
func TestProvisionTracksArtifactRepositoryCreation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		line        string
		wantCreated bool
		wantLabel   string
	}{
		{
			name:        "created",
			line:        "INFO " + snapshot.ArtifactRepositoryCreatedLine + " repository=projects/acme/locations/us-west1/repositories/ate-images",
			wantCreated: true,
			wantLabel:   steps.ArtifactRepositoryCreateLabel,
		},
		{
			name:        "already existed",
			line:        "INFO " + snapshot.ArtifactRepositoryExistingLine + " repository=projects/acme/locations/us-west1/repositories/ate-images",
			wantCreated: false,
			wantLabel:   steps.ArtifactRepositoryExistingLabel,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := state.NewSetup()
			st.ProjectID = "acme"
			st.NewCluster(st.ClusterName)
			deps := &Deps{
				Setup:   st,
				Runner:  execx.DryRun{Delay: time.Millisecond},
				Builder: snapshot.NewBuilder(t.TempDir(), true),
				DryRun:  true,
			}
			scr := newProvisionScreen(deps)
			scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
			scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: tc.line}})
			if st.CreatedCurrentArtifactRepository() != tc.wantCreated {
				t.Errorf("CreatedCurrentArtifactRepository() = %v, want %v", st.CreatedCurrentArtifactRepository(), tc.wantCreated)
			}
			view := scr.View(120)
			if !strings.Contains(view, tc.wantLabel) {
				t.Errorf("provision view missing %q:\n%s", tc.wantLabel, view)
			}
		})
	}

	t.Run("retry keeps created repo; switching target does not inherit it", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Millisecond},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps)
		// Attempt 1 confirms repository creation, then fails a later step.
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAcceptedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreatedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("cluster failed")}})
		// Retry sees "already exists" on attempt 2, but remembers attempt 1 created it.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if !st.CreatedCurrentArtifactRepository() {
			t.Fatal("retry lost CreatedCurrentArtifactRepository() after attempt 1 confirmed creation")
		}
		if view := scr.View(120); !strings.Contains(view, steps.ArtifactRepositoryCreateLabel) {
			t.Errorf("retry changed checklist label away from create:\n%s", view)
		}

		// Backing out and targeting a different pre-existing repository must
		// not inherit the first repository's created status.
		st.ArtifactRegistryRepository = "shared-images"
		scr2 := newProvisionScreen(deps)
		scr2.Update(execEvMsg{owner: scr2.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr2.Update(execEvMsg{owner: scr2.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("different pre-existing repository inherited created status")
		}
		if !st.SawExistingArtifactRepository() {
			t.Fatal("expected SawExistingArtifactRepository() for different pre-existing repository")
		}
		if view := scr2.View(120); !strings.Contains(view, steps.ArtifactRepositoryExistingLabel) {
			t.Errorf("view for different pre-existing repo missing %q:\n%s", steps.ArtifactRepositoryExistingLabel, view)
		}
	})

	t.Run("accepted create with interrupted poll downgrades to unconfirmed on retry", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Millisecond},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps)
		// Attempt 1 accepts Create, then polling fails before Created is logged.
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAcceptedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("poll failed")}})
		// Retry sees "already exists": since LRO completion was never observed,
		// do not claim created (--delete-repository) or pre-existing.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("unconfirmed accepted LRO should not mark CreatedCurrentArtifactRepository()")
		}
		if st.SawExistingArtifactRepository() {
			t.Fatal("unconfirmed accepted LRO should not claim repository was pre-existing")
		}
		st.ArtifactRegistryRepository = "other-repo"
		if got := st.OtherCreatedArtifactRepositories(); len(got) != 0 {
			t.Fatalf("OtherCreatedArtifactRepositories() = %v, want empty for unconfirmed accepted LRO", got)
		}
	})

	t.Run("first-attempt 409 conflict still records pre-existing repository", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Millisecond},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps)
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("first-attempt 409 should not mark CreatedCurrentArtifactRepository()")
		}
		if !st.SawExistingArtifactRepository() {
			t.Fatal("first-attempt 409 should record SawExistingArtifactRepository()")
		}
	})

	t.Run("leaving provision screen mid-run marks target unconfirmed on return", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Second},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		// Backing out during substrate fetch (before any bootstrap Step line)
		// must not mark the target unconfirmed.
		scrFetch := newProvisionScreen(deps)
		scrFetch.Init()
		scrFetch.Update(execEvMsg{owner: scrFetch.comp, ev: execx.Event{Line: "Fetching Substrate..."}})
		scrFetch.Stop()
		scrAfterFetch := newProvisionScreen(deps)
		scrAfterFetch.Update(execEvMsg{owner: scrAfterFetch.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scrAfterFetch.Update(execEvMsg{owner: scrAfterFetch.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if !st.SawExistingArtifactRepository() {
			t.Fatal("backing out before setup-gcp started should not mark repository unconfirmed")
		}

		// Backing out once setup-gcp has started (a Step line was seen) marks
		// the target unconfirmed because the orphaned process may still create
		// the repository.
		st2 := state.NewSetup()
		st2.ProjectID = "acme"
		st2.NewCluster(st2.ClusterName)
		deps2 := &Deps{
			Setup:   st2,
			Runner:  execx.DryRun{Delay: time.Second},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps2)
		scr.Init()
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 1/10: Enabling required APIs..."}})
		scr.Stop()

		scr2 := newProvisionScreen(deps2)
		scr2.Update(execEvMsg{owner: scr2.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr2.Update(execEvMsg{owner: scr2.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if st2.CreatedCurrentArtifactRepository() {
			t.Fatal("interrupted run should not mark CreatedCurrentArtifactRepository()")
		}
		if st2.SawExistingArtifactRepository() {
			t.Fatal("interrupted run should not claim repository was pre-existing")
		}
	})

	t.Run("failed creation LRO clears tentative accepted status", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Millisecond},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps)
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAcceptedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateFailedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("operation failed")}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("failed creation LRO left CreatedCurrentArtifactRepository() true")
		}
		// If the user now creates the repo by hand and retries, it is observed as pre-existing.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("hand-created repository after failed LRO should not be marked created by this run")
		}
		if !st.SawExistingArtifactRepository() {
			t.Fatal("expected SawExistingArtifactRepository() after failed LRO + hand creation")
		}
		// Switching targets must not report the failed repo in OtherCreatedArtifactRepositories.
		st.ArtifactRegistryRepository = "other-repo"
		if got := st.OtherCreatedArtifactRepositories(); len(got) != 0 {
			t.Fatalf("OtherCreatedArtifactRepositories() = %v, want empty after failed LRO", got)
		}
	})

	t.Run("dropped create request before response leaves retry unconfirmed rather than pre-existing", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Millisecond},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps)
		// Attempt 1 sends Create, then disconnects before any response arrives.
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("connection reset")}})
		// Attempt 2 finds the repo existing on GCP, then fails a later step.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("bucket failed")}})
		// Attempt 3 also finds it existing: origin must remain unconfirmed, not pre-existing.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("unconfirmed retry should not mark CreatedCurrentArtifactRepository()")
		}
		if st.SawExistingArtifactRepository() {
			t.Fatal("unconfirmed retry should not claim repository was pre-existing")
		}
		if view := scr.View(120); strings.Contains(view, steps.ArtifactRepositoryExistingLabel) {
			t.Errorf("unconfirmed retry should not switch checklist label to existing:\n%s", view)
		}
	})

	t.Run("unconfirmed attempt survives later accepted-then-failed LRO", func(t *testing.T) {
		st := state.NewSetup()
		st.ProjectID = "acme"
		st.NewCluster(st.ClusterName)
		deps := &Deps{
			Setup:   st,
			Runner:  execx.DryRun{Delay: time.Millisecond},
			Builder: snapshot.NewBuilder(t.TempDir(), true),
			DryRun:  true,
		}
		scr := newProvisionScreen(deps)
		// Attempt 1 drops after Requesting -> Unconfirmed (everUnconfirmed=true).
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "Step 2/10: Creating Artifact Registry repository..."}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("connection reset")}})
		// Attempt 2 gets Accepted, then its LRO fails with ALREADY_EXISTS.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAttemptLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateAcceptedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryCreateFailedLine}})
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Done: true, Err: errors.New("operation failed")}})
		// Attempt 3 sees "already exists": must stay unconfirmed, not pre-existing.
		scr.Update(key("r"))
		scr.Update(execEvMsg{owner: scr.comp, ev: execx.Event{Line: "INFO " + snapshot.ArtifactRepositoryExistingLine}})
		if st.CreatedCurrentArtifactRepository() {
			t.Fatal("unconfirmed attempt should not mark CreatedCurrentArtifactRepository()")
		}
		if st.SawExistingArtifactRepository() {
			t.Fatal("failed LRO after earlier unconfirmed attempt must not claim repository was pre-existing")
		}
		if view := scr.View(120); strings.Contains(view, steps.ArtifactRepositoryExistingLabel) {
			t.Errorf("unconfirmed retry should not switch checklist label to existing:\n%s", view)
		}
	})
}
