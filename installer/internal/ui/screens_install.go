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
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/ai-on-gke/substrate-gke/installer/internal/doctor"
	"github.com/ai-on-gke/substrate-gke/installer/internal/gcp"
	"github.com/ai-on-gke/substrate-gke/installer/internal/snapshot"
	"github.com/ai-on-gke/substrate-gke/installer/internal/state"
	"github.com/ai-on-gke/substrate-gke/installer/internal/steps"
	"github.com/ai-on-gke/substrate-gke/installer/internal/theme"
)

// ─── Provision GCP resources ───────────────────────────────────────────────

type provisionScreen struct {
	deps             *Deps
	comp             *execComp
	checkingDocker   bool
	dockerError      string
	bootstrapStarted bool
}

type provisionDockerMsg struct {
	owner    *provisionScreen
	failures []failedCheck
}

func newProvisionScreen(deps *Deps) *provisionScreen {
	return &provisionScreen{
		deps: deps,
		comp: newExecComp(deps.Runner, deps.Builder.Bootstrap(deps.Setup), steps.Bootstrap(deps.Builder.FetchLabel(), deps.Setup.CreatesArtifactRepository(), deps.Setup.ClusterIsNew, deps.Setup.EnableBetaAPIs), deps.LogPath),
	}
}

func (s *provisionScreen) setArtifactRepositoryLabel(label string) {
	for i := range s.comp.items {
		if s.comp.items[i].Label == steps.ArtifactRepositoryCreateLabel || s.comp.items[i].Label == steps.ArtifactRepositoryExistingLabel {
			s.comp.items[i].Label = label
		}
	}
}

func (s *provisionScreen) Init() tea.Cmd {
	s.dockerError = ""
	s.bootstrapStarted = false
	s.setArtifactRepositoryLabel(steps.ArtifactRepositoryCreateLabel)
	st := s.deps.Setup
	if s.deps.DryRun || !st.CreatesArtifactRepository() || !s.deps.Builder.BuildsWithDocker(st) {
		return s.comp.start()
	}
	s.checkingDocker = true
	registry := st.BuildRepository()
	return func() tea.Msg {
		msg := provisionDockerMsg{owner: s}
		for _, check := range doctor.DockerChecks(registry) {
			if res := check.Run(context.Background()); res.Status == doctor.Fail {
				msg.failures = append(msg.failures, failedCheck{check.Name, res})
			}
		}
		return msg
	}
}
func (s *provisionScreen) CapturesText() bool { return false }
func (s *provisionScreen) logComp() *execComp { return s.comp }
func (s *provisionScreen) Stop() {
	if s.comp.running() && s.bootstrapStarted {
		s.deps.Setup.MarkArtifactRepositoryInterrupted()
	}
	s.comp.stop()
}

func (s *provisionScreen) Hints() []Hint {
	switch {
	case s.checkingDocker:
		return []Hint{{"b/esc", "back"}}
	case s.comp.ok():
		return []Hint{{"enter", "continue"}}
	case s.comp.failed != nil || s.dockerError != "":
		return []Hint{{"r", "retry"}, {"b", "back"}}
	}
	return nil
}

func (s *provisionScreen) Update(msg tea.Msg) tea.Cmd {
	if m, ok := msg.(provisionDockerMsg); ok {
		if m.owner != s {
			return nil
		}
		s.checkingDocker = false
		if len(m.failures) > 0 {
			s.dockerError = dockerProblem(m.failures, "r")
			return nil
		}
		return s.comp.start()
	}
	if s.checkingDocker {
		if key, ok := msg.(tea.KeyMsg); ok && (key.String() == "b" || key.String() == "esc") {
			return goBack
		}
		return nil
	}
	if m, ok := msg.(execEvMsg); ok && m.owner == s.comp {
		if m.ev.Done {
			s.deps.Setup.FinalizeArtifactRepositoryAttempt()
		} else {
			if strings.Contains(m.ev.Line, "Step ") {
				s.bootstrapStarted = true
			}
			switch {
			case strings.Contains(m.ev.Line, snapshot.ArtifactRepositoryCreateAttemptLine):
				s.deps.Setup.MarkArtifactRepositoryCreateAttempted()
			case strings.Contains(m.ev.Line, snapshot.ArtifactRepositoryCreateAcceptedLine):
				s.deps.Setup.MarkArtifactRepositoryCreateAccepted()
				s.setArtifactRepositoryLabel(steps.ArtifactRepositoryCreateLabel)
			case strings.Contains(m.ev.Line, snapshot.ArtifactRepositoryCreateFailedLine):
				s.deps.Setup.MarkArtifactRepositoryCreateFailed()
			case strings.Contains(m.ev.Line, snapshot.ArtifactRepositoryCreatedLine):
				s.deps.Setup.MarkArtifactRepositoryCreated()
				s.setArtifactRepositoryLabel(steps.ArtifactRepositoryCreateLabel)
			case strings.Contains(m.ev.Line, snapshot.ArtifactRepositoryExistingLine):
				// If an earlier attempt in this same run confirmed it created
				// the current target repository, keep it recorded as created;
				// if an earlier attempt or accepted LRO never completed, treat
				// it as unconfirmed rather than pre-existing.
				s.deps.Setup.MarkArtifactRepositoryExisting()
				if s.deps.Setup.SawExistingArtifactRepository() {
					s.setArtifactRepositoryLabel(steps.ArtifactRepositoryExistingLabel)
				}
			}
		}
	}
	if cmd, handled := s.comp.update(msg); handled {
		return cmd
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		switch key.String() {
		case "enter":
			if s.comp.ok() {
				return goNext
			}
		case "r":
			if s.dockerError != "" {
				return s.Init()
			}
			if s.comp.failed != nil {
				s.bootstrapStarted = false
				s.setArtifactRepositoryLabel(steps.ArtifactRepositoryCreateLabel)
				return s.comp.restart()
			}
		case "b", "esc":
			if !s.comp.running() {
				s.comp.stop()
				return goBack
			}
		}
	}
	return nil
}

func (s *provisionScreen) View(w int) string {
	st := s.deps.Setup
	var b strings.Builder
	b.WriteString(theme.Title.Render("Provision GCP resources") + "\n")
	// Wrapped to the content width: an unwrapped line is not folded by the
	// terminal but cut by Bubble Tea's renderer, so at 80 columns most of a
	// long header was simply not shown.
	sub := theme.Subtle.Width(max(w-2, 20))
	switch {
	case st.ClusterIsNew:
		b.WriteString(sub.Render(fmt.Sprintf(
			"Creating cluster %s (%s, %s channel) in %s — expect 8–12 minutes. All steps are idempotent.", st.ClusterName, st.ClusterVersion, st.ReleaseChannel, st.Zone)) + "\n\n")
	case st.EnableBetaAPIs:
		// The cluster badged ready and went straight here, so nothing has
		// prepared the user for an update: say it is not needed, and why it
		// happens anyway. It is rarely the only one: bootstrap reconciles
		// Workload Identity and managed OpenTelemetry too, each its own
		// control-plane update of about the same length.
		b.WriteString(sub.Render(fmt.Sprintf(
			"%s serves the PodCertificate APIs as v1 and needs no beta APIs, but bootstrap turns them on for every cluster: about ten minutes, and it may make other control-plane updates of the same length. Then the bucket, IAM, and dashboards.", st.ClusterName)) + "\n\n")
	default:
		b.WriteString(sub.Render(fmt.Sprintf(
			"Cluster %s already exists. Bootstrap fills in the bucket, IAM, and dashboards, and updates the cluster only where it differs from what Substrate needs.", st.ClusterName)) + "\n\n")
	}
	if s.checkingDocker {
		b.WriteString("Checking Docker and registry credentials...\n")
	} else if s.dockerError != "" {
		// Wrapped to the content width, or Bubble Tea's renderer cuts the
		// detail and fix lines at the edge.
		b.WriteString(theme.Bad.Width(max(w-2, 20)).Render(s.dockerError))
	} else {
		b.WriteString(s.comp.view(w))
	}
	if s.comp.ok() {
		b.WriteString("\n" + theme.Good.Render("GCP resources are ready. Press [enter] to turn on Substrate."))
	}
	return b.String()
}

// ─── Turn on Substrate (control plane) ─────────────────────────────────────

type controlPlaneScreen struct {
	deps       *Deps
	comp       *execComp
	showDrawer bool
}

func newControlPlaneScreen(deps *Deps) *controlPlaneScreen {
	return &controlPlaneScreen{
		deps: deps,
		comp: newExecComp(deps.Runner, deps.Builder.DeployAteSystem(deps.Setup), steps.Deploy(deps.Setup.Prebuilt(), atenetInstalled(deps.Setup)), deps.LogPath),
	}
}

func (s *controlPlaneScreen) Init() tea.Cmd      { return s.comp.start() }
func (s *controlPlaneScreen) CapturesText() bool { return false }
func (s *controlPlaneScreen) logComp() *execComp { return s.comp }

func (s *controlPlaneScreen) Hints() []Hint {
	hints := []Hint{{"m", "command drawer"}}
	switch {
	case s.comp.ok():
		hints = append(hints, Hint{"enter", "continue"})
	case s.comp.failed != nil:
		hints = append(hints, Hint{"r", "retry"}, Hint{"b", "back"})
	}
	return hints
}

func (s *controlPlaneScreen) Update(msg tea.Msg) tea.Cmd {
	if cmd, handled := s.comp.update(msg); handled {
		return cmd
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		switch key.String() {
		case "m":
			s.showDrawer = !s.showDrawer
		case "enter":
			if s.comp.ok() {
				return goNext
			}
		case "r":
			if s.comp.failed != nil {
				return s.comp.restart()
			}
		case "b", "esc":
			if !s.comp.running() {
				s.comp.stop()
				return goBack
			}
		}
	}
	return nil
}

func (s *controlPlaneScreen) View(w int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render("Turn on Substrate") + "\n")
	atenet := atenetInstalled(s.deps.Setup)
	subtitle := "Builds the control-plane images from the substrate checkout with ko and\ninstalls CRDs, the API server, controller, " + atenet + "and atelet."
	if s.deps.Setup.Prebuilt() {
		subtitle = "Installs CRDs, the API server, controller, " + atenet + "and atelet from\n" + s.deps.Setup.ImageSummary() + "."
	}
	if s.deps.Setup.NoAtenetEgress {
		subtitle += "\nEgress gateway: skipped (" + snapshot.NoAtenetEgressEnv + ")."
	} else {
		subtitle += "\nEgress credential provider: " + snapshot.CredentialProvider() + " (set ATE_CREDENTIAL_PROVIDER to change it)."
	}
	if s.deps.Setup.NoAtenetRouter {
		subtitle += "\nIngress router: skipped (" + snapshot.NoAtenetRouterEnv + ")."
	} else {
		subtitle += "\nIngress router allowlist: " + snapshot.IngressAllowlistSummary(s.deps.Setup) + "."
	}
	b.WriteString(theme.Subtle.Render(subtitle) + "\n\n")
	b.WriteString(s.comp.view(w))

	if s.showDrawer {
		env := strings.Join(s.comp.spec.Env, "\n")
		b.WriteString("\n" + theme.Panel.Width(min(w-4, 90)).Render(
			theme.Title.Render("Environment for "+s.comp.spec.Display)+"\n"+theme.Subtle.Render(env)))
	}
	if s.comp.ok() {
		b.WriteString("\n" + theme.Good.Render("The Substrate control plane is running. Press [enter] to continue."))
	}
	return b.String()
}

// atenetInstalled names the atenet gateways the control-plane deploy installs,
// as an item of the subtitle's and the checklist's lists: "atenet" for both,
// the one that is left when the other is skipped, and nothing when both are.
func atenetInstalled(st *state.Setup) string {
	switch {
	case st.NoAtenetRouter && st.NoAtenetEgress:
		return ""
	case st.NoAtenetRouter:
		return "atenet-egress, "
	case st.NoAtenetEgress:
		return "atenet-router, "
	}
	return "atenet, "
}

// ─── Choose your sandbox runtime ───────────────────────────────────────────

// clusterKVMMsg is the answer to the KVM probe Init starts. It names the
// cluster it asked about: screens are rebuilt on every visit, so an answer
// can arrive at a later sandboxScreen than the one that asked.
type clusterKVMMsg struct {
	cluster string
	ready   bool
	err     error
}

type sandboxScreen struct {
	deps            *Deps
	cursor          int
	confirmingNoKVM bool
	// kvmPending is true while the probe Init started is in flight. Until
	// it answers, a cluster not already known to be KVM-ready reads as
	// "checking" rather than as having no KVM-capable pool, and Micro-VM
	// cannot be confirmed.
	kvmPending   bool
	kvmErr       error
	missingTools []string
	comp         *execComp
}

func newSandboxScreen(deps *Deps) *sandboxScreen {
	var missing []string
	if !deps.DryRun {
		missing = doctor.MissingMicroVMTools()
	}
	cur := 0
	if deps.Setup.MicroVM() && len(missing) == 0 {
		cur = 1
	}
	return &sandboxScreen{deps: deps, cursor: cur, missingTools: missing}
}

func (s *sandboxScreen) Init() tea.Cmd {
	if s.deps.GCP == nil || s.deps.GCP.DryRun {
		return nil
	}
	s.kvmPending = true
	st := s.deps.Setup
	project, cluster, zone := st.ProjectID, st.ClusterName, st.Zone
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ready, err := s.deps.GCP.ClusterKVMReady(ctx, project, cluster, zone)
		return clusterKVMMsg{cluster: cluster, ready: ready, err: err}
	}
}

// awaitingKVM reports whether Micro-VM has to wait for the probe: the
// cluster is not already known to be KVM-ready and the answer is not in.
func (s *sandboxScreen) awaitingKVM() bool {
	return s.kvmPending && !s.deps.Setup.ClusterKVMReady
}

func (s *sandboxScreen) CapturesText() bool { return false }
func (s *sandboxScreen) logComp() *execComp { return s.comp }

func (s *sandboxScreen) Hints() []Hint {
	if s.comp != nil {
		if s.comp.ok() {
			return []Hint{{"enter", "continue"}}
		}
		if s.comp.failed != nil {
			return []Hint{{"r", "retry"}, {"s", "skip"}}
		}
		return nil
	}
	if s.confirmingNoKVM {
		return []Hint{{"y", "stage anyway"}, {"n", "keep gVisor"}}
	}
	if len(s.missingTools) > 0 {
		return []Hint{{"enter", "confirm"}, {"b", "back"}}
	}
	if s.cursor == 1 && s.awaitingKVM() {
		return []Hint{{"1/2", "choose"}, {"b", "back"}}
	}
	return []Hint{{"1/2", "choose"}, {"enter", "confirm"}, {"b", "back"}}
}

func (s *sandboxScreen) startMicroVMStage() tea.Cmd {
	s.confirmingNoKVM = false
	s.deps.Setup.SandboxClass = state.SandboxMicroVM
	s.comp = newExecComp(s.deps.Runner, s.deps.Builder.InstallMicroVMDeps(s.deps.Setup), steps.MicroVMDeps(s.deps.Builder.FetchLabel()), s.deps.LogPath)
	return s.comp.start()
}

func (s *sandboxScreen) Update(msg tea.Msg) tea.Cmd {
	if kvm, ok := msg.(clusterKVMMsg); ok {
		if kvm.cluster != s.deps.Setup.ClusterName {
			return nil
		}
		s.kvmPending = false
		s.kvmErr = kvm.err
		if kvm.err == nil {
			s.deps.Setup.ClusterKVMReady = kvm.ready
			if kvm.ready {
				// A no-KVM prompt raised on an earlier answer (a second
				// probe from a revisit can land later) no longer applies;
				// drop it rather than leave 1/2/enter swallowed behind a
				// hidden y/n.
				s.confirmingNoKVM = false
			}
		}
		return nil
	}
	if s.comp != nil {
		if cmd, handled := s.comp.update(msg); handled {
			if s.comp.ok() {
				s.deps.Setup.MicroVMDeployed = true
			}
			return cmd
		}
		if key, ok := msg.(tea.KeyMsg); ok {
			switch key.String() {
			case "enter":
				if s.comp.ok() {
					return goNext
				}
			case "r":
				if s.comp.failed != nil {
					return s.comp.restart()
				}
			case "s":
				if s.comp.failed != nil {
					// The cluster keeps the gVisor config ate-setup already
					// applied, so a skipped micro-VM install leaves a working
					// install rather than a broken one. Record the class the
					// cluster actually ended up with.
					s.deps.Setup.SandboxClass = state.SandboxGVisor
					return goNext
				}
			}
		}
		return nil
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	if s.confirmingNoKVM {
		switch key.String() {
		case "y", "Y":
			return s.startMicroVMStage()
		case "n", "N", "esc", "1":
			s.confirmingNoKVM = false
			s.cursor = 0
		}
		return nil
	}
	switch key.String() {
	case "1", "up", "k":
		s.cursor = 0
	case "2", "down", "j":
		if len(s.missingTools) == 0 {
			s.cursor = 1
		}
	case "b", "esc":
		return goBack
	case "enter":
		if s.cursor == 0 || len(s.missingTools) > 0 {
			s.deps.Setup.SandboxClass = state.SandboxGVisor
			return goNext
		}
		if s.awaitingKVM() {
			// Asking "stage anyway?" now would warn about a missing
			// KVM pool nobody has checked for yet. The view says the
			// check is running, and it answers within its timeout.
			return nil
		}
		if !s.deps.Setup.ClusterKVMReady {
			s.confirmingNoKVM = true
			return nil
		}
		return s.startMicroVMStage()
	}
	return nil
}

func (s *sandboxScreen) View(w int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render(state.Sandbox.Title()) + "\n")
	b.WriteString(theme.Subtle.Render(
		"gVisor is installed with the control plane and needs nothing here.\n"+
			"Micro-VM is opt-in: its sandbox binaries are staged to the snapshot\nbucket and a cluster-wide SandboxConfig is applied.") + "\n\n")

	if s.comp != nil {
		b.WriteString(s.comp.view(w))
		if s.comp.ok() {
			b.WriteString("\n" + theme.Good.Render("Micro-VM SandboxConfig applied. Press [enter] to continue."))
		}
		return b.String()
	}

	opt2 := "[2] Micro-VM (kata + cloud-hypervisor) — stage assets and apply the SandboxConfig"
	if len(s.missingTools) > 0 {
		opt2 = "[2] Micro-VM (kata + cloud-hypervisor) — unavailable on this host"
	}
	options := []string{
		"[1] gVisor — already installed, nothing more to do",
		opt2,
	}
	for i, opt := range options {
		if i == s.cursor {
			b.WriteString(theme.Selected.Render(" "+opt+" ") + "\n")
		} else {
			b.WriteString(theme.Subtle.Render("  "+opt) + "\n")
		}
	}

	if len(s.missingTools) > 0 {
		b.WriteString("\n" + theme.Warning.Render(
			fmt.Sprintf("Note: Micro-VM staging is unavailable on this workstation (missing %s on PATH;\n"+
				"the Micro-VM sandbox and demo require %s).",
				strings.Join(s.missingTools, ", "), strings.Join(doctor.MicroVMTools, ", "))))
		return b.String()
	}

	st := s.deps.Setup
	switch {
	case st.ClusterKVMReady:
		b.WriteString("\n" + theme.Good.Render(
			fmt.Sprintf("%s Cluster %q has a KVM-capable node pool (nested virtualization enabled).",
				theme.GlyphDone, st.ClusterName)))
	case s.kvmPending:
		msg := fmt.Sprintf("Checking whether cluster %q has a KVM-capable node pool…", st.ClusterName)
		if s.cursor == 1 {
			msg += "\nWait for the check to finish before selecting Micro-VM."
		}
		b.WriteString("\n" + theme.Subtle.Render(msg))
	case s.kvmErr != nil:
		b.WriteString("\n" + theme.Warning.Render(
			fmt.Sprintf("Note: could not check whether cluster %q has a KVM-capable node pool (%v).\n"+
				"Micro-VM workers need /dev/kvm (enableNestedVirtualization or a -metal machine type),\n"+
				"or they will stay Pending and the demo will time out.",
				st.ClusterName, s.kvmErr)))
	default:
		b.WriteString("\n" + theme.Warning.Render(
			fmt.Sprintf("Note: cluster %q has no KVM-capable node pool yet. Micro-VM workers need /dev/kvm\n"+
				"(enableNestedVirtualization or a -metal machine type),\n"+
				"or they will stay Pending and the demo will time out.",
				st.ClusterName)))
	}
	if !st.ClusterKVMReady && s.confirmingNoKVM {
		// After a failed probe nothing is known about the pools, so the
		// prompt must not assert the outcome the note above could not check.
		warning := "Micro-VM workers will stay Pending on this cluster and the demo will time out.\n"
		if s.kvmErr != nil {
			warning = "Could not verify a KVM-capable node pool; Micro-VM workers may stay Pending and the demo may time out.\n"
		}
		b.WriteString("\n\n" + theme.Warning.Render(warning+
			"Press [y] to stage anyway, or [n] to keep gVisor."))
	}
	return b.String()
}

// ─── Install Filestore CSI driver ──────────────────────────────────────────

type filestoreScreen struct {
	deps            *Deps
	cursor          int
	comp            *execComp
	nothingChanged  bool
	pastPreCheck    bool
	everChanged     bool
	v11NeedsPreview bool
}

func newFilestoreScreen(deps *Deps) *filestoreScreen {
	scr := &filestoreScreen{
		deps:            deps,
		everChanged:     deps.Setup.FilestoreCSIDeployed || deps.Setup.FilestoreCSIFailed,
		v11NeedsPreview: snapshot.TargetIsV11OrLater(deps.Builder, deps.Setup) && !snapshot.ExternalVolumesEnabled(),
	}
	if scr.v11NeedsPreview {
		// Default to Skip when ExternalVolumes is not enabled in ATE_PREVIEW,
		// so a standard GA install does not walk into a guaranteed pre-check stop.
		scr.cursor = 1
	}
	return scr
}

func (s *filestoreScreen) Init() tea.Cmd      { return nil }
func (s *filestoreScreen) CapturesText() bool { return false }
func (s *filestoreScreen) logComp() *execComp { return s.comp }

func (s *filestoreScreen) Stop() {
	if s.comp != nil {
		switch {
		case s.comp.running():
			if s.everChanged || s.pastPreCheck {
				s.deps.Setup.FilestoreCSIFailed = true
			}
		case s.comp.failed != nil:
			if s.everChanged || !s.nothingChanged {
				s.deps.Setup.FilestoreCSIFailed = true
			}
		}
		s.comp.stop()
	}
}

func (s *filestoreScreen) Skip() tea.Cmd {
	if s.comp != nil {
		if s.comp.running() {
			return nil
		}
		if s.comp.ok() {
			s.everChanged = true
			s.deps.Setup.FilestoreCSIDeployed, s.deps.Setup.FilestoreCSIFailed = true, false
			return goNext
		}
		if s.comp.failed != nil {
			s.deps.Setup.FilestoreCSIFailed = s.everChanged || !s.nothingChanged
			return goNext
		}
	}
	return goNext
}

func (s *filestoreScreen) Hints() []Hint {
	if s.comp != nil {
		if s.comp.ok() {
			return []Hint{{"enter", "continue"}}
		}
		if s.comp.failed != nil {
			return []Hint{{"r", "retry"}, {"s", "skip"}}
		}
		return nil
	}
	return []Hint{{"1/2", "choose"}, {"enter", "confirm"}, {"s", "skip"}, {"b", "back"}}
}

func (s *filestoreScreen) Update(msg tea.Msg) tea.Cmd {
	if s.comp != nil {
		if m, ok := msg.(execEvMsg); ok && m.owner == s.comp {
			if !m.ev.Done {
				if strings.Contains(m.ev.Line, snapshot.FilestoreNothingChangedLine) {
					s.nothingChanged = true
				}
				if strings.Contains(m.ev.Line, "Disabling managed") ||
					strings.Contains(m.ev.Line, snapshot.FilestoreAddonOffLine) ||
					strings.Contains(m.ev.Line, "Configuring Service Account") ||
					strings.Contains(m.ev.Line, "Applying Substrate Filestore CSI Driver Overlay") {
					s.pastPreCheck = true
				}
			} else if m.ev.Err != nil && !s.nothingChanged {
				// Sticky across retries: once any attempt failed past the
				// pre-check, a later pre-check stop must not hide earlier
				// side effects (disabled addon / IAM grants).
				s.everChanged = true
			}
		}
		if cmd, handled := s.comp.update(msg); handled {
			return cmd
		}
		if key, ok := msg.(tea.KeyMsg); ok {
			switch key.String() {
			case "enter":
				if s.comp.ok() {
					s.everChanged = true
					s.deps.Setup.FilestoreCSIDeployed, s.deps.Setup.FilestoreCSIFailed = true, false
					return goNext
				}
			case "r":
				if s.comp.failed != nil {
					s.nothingChanged = false
					s.pastPreCheck = false
					return s.comp.restart()
				}
			case "s":
				if s.comp.failed != nil {
					// Only treat skipping as clean when neither this attempt
					// nor any earlier attempt got past the pre-check.
					s.deps.Setup.FilestoreCSIFailed = s.everChanged || !s.nothingChanged
					return goNext
				}
			}
		}
		return nil
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	switch key.String() {
	case "1", "up", "k":
		s.cursor = 0
	case "2", "down", "j":
		s.cursor = 1
	case "s":
		return goNext
	case "b", "esc":
		return goBack
	case "enter":
		if s.cursor == 1 {
			return goNext
		}
		s.nothingChanged = false
		s.pastPreCheck = false
		s.deps.Setup.FilestoreCSIDeployed, s.deps.Setup.FilestoreCSIFailed = false, false
		s.comp = newExecComp(s.deps.Runner, s.deps.Builder.DeployFilestoreCSI(s.deps.Setup), steps.FilestoreCSI(), s.deps.LogPath)
		return s.comp.start()
	}
	return nil
}

func (s *filestoreScreen) View(w int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render(state.FilestoreCSI.Title()) + "\n")
	st := s.deps.Setup
	skip := "[2] Skip — I'll configure storage drivers later"
	b.WriteString(theme.Subtle.Width(max(w-2, 20)).Render("Optional: install GCP Filestore CSI Driver configured for Substrate.") + "\n")
	if !st.ClusterIsNew && st.ClusterFilestoreAddon {
		// The managed driver is on and may be serving workloads. Installing
		// turns it off before Substrate's driver is up, so say that here;
		// skipping leaves the managed driver as it is. Wrapped to the
		// content width, or Bubble Tea's renderer cuts it at the edge.
		b.WriteString(theme.Warning.Width(max(w-2, 20)).Render("GKE's managed Filestore CSI driver is on for this cluster. Installing turns it off first, so pods using Filestore volumes lose their driver until Substrate's is running.") + "\n")
		skip = "[2] Skip — keep GKE's managed Filestore CSI driver"
	} else {
		b.WriteString(theme.Subtle.Render("Note: This will disable the managed Filestore CSI driver if enabled.") + "\n")
	}
	if s.v11NeedsPreview {
		b.WriteString(theme.Warning.Width(max(w-2, 20)).Render("Substrate v1.1+ requires the ExternalVolumes preview gate on ate-api-server (export ATE_PREVIEW=ExternalVolumes before starting the installer; preview gates opt out of rollback guarantees). Skip is selected by default; choose Install if this cluster already has ExternalVolumes enabled.") + "\n")
	}
	b.WriteString("\n")

	if s.comp != nil {
		b.WriteString(s.comp.view(w))
		if s.comp.ok() {
			b.WriteString("\n" + theme.Good.Render("Filestore CSI driver deployed. Press [enter] to continue."))
		}
		return b.String()
	}

	options := []string{
		"[1] Install Filestore CSI driver (Substrate overlay)",
		skip,
	}
	for i, opt := range options {
		if i == s.cursor {
			b.WriteString(theme.Selected.Render(" "+opt+" ") + "\n")
		} else {
			b.WriteString(theme.Subtle.Render("  "+opt) + "\n")
		}
	}
	return b.String()
}

// ─── Configure autoscaling ─────────────────────────────────────────────────

type poolsMsg struct {
	owner *autoscalingScreen
	pools []gcp.NodePool
	err   error
}

type autoscalingScreen struct {
	deps *Deps
	// mode: "loading", "choose", "bounds", "exec"
	mode string
	// pools are the pools the user may autoscale; system are the ones
	// setup-gcp created for Substrate's system components and PostgreSQL,
	// listed greyed out so the user sees why they are not offered.
	pools  []gcp.NodePool
	system []gcp.NodePool
	err    error
	cursor int
	minIn  textinput.Model
	maxIn  textinput.Model
	focus  int
	comp   *execComp
}

func newAutoscalingScreen(deps *Deps) *autoscalingScreen {
	mk := func(v int) textinput.Model {
		in := textinput.New()
		in.SetValue(strconv.Itoa(v))
		in.CharLimit = 4
		in.Prompt = "  "
		in.Width = 6
		return in
	}
	return &autoscalingScreen{
		deps:  deps,
		mode:  "loading",
		minIn: mk(deps.Setup.AutoscaleMin),
		maxIn: mk(deps.Setup.AutoscaleMax),
	}
}

func (s *autoscalingScreen) Init() tea.Cmd {
	st := s.deps.Setup
	return func() tea.Msg {
		pools, err := s.deps.GCP.ListNodePools(context.Background(), st.ProjectID, st.ClusterName, st.Zone)
		return poolsMsg{s, pools, err}
	}
}

func (s *autoscalingScreen) CapturesText() bool { return s.mode == "bounds" }
func (s *autoscalingScreen) logComp() *execComp { return s.comp }

func (s *autoscalingScreen) Hints() []Hint {
	switch s.mode {
	case "choose":
		return []Hint{{"↑/↓", "select"}, {"enter", "confirm"}, {"s", "skip"}, {"b", "back"}}
	case "bounds":
		return []Hint{{"tab", "min/max"}, {"enter", "apply"}, {"esc", "back"}}
	case "exec":
		if s.comp.ok() {
			return []Hint{{"enter", "continue"}}
		}
		if s.comp != nil && s.comp.failed != nil {
			return []Hint{{"r", "retry"}, {"s", "skip"}}
		}
	}
	return nil
}

func (s *autoscalingScreen) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case poolsMsg:
		if m.owner != s {
			return nil
		}
		s.pools, s.system, s.err = nil, nil, m.err
		s.mode = "choose"
		// setup-gcp's system pools are one fixed node each, pinned by label
		// and taint: autoscaling ate-postgres lets the autoscaler move the
		// database's only node, and ate-system-infra the control plane's.
		// Keep them out of the cursor's reach.
		for _, p := range m.pools {
			if p.System() {
				s.system = append(s.system, p)
			} else {
				s.pools = append(s.pools, p)
			}
		}
		// Preselect the pool setup-gcp creates.
		for i, p := range s.pools {
			if p.Name == s.deps.Setup.NodePool {
				s.cursor = i
			}
		}
		return nil
	}

	if s.comp != nil {
		if cmd, handled := s.comp.update(msg); handled {
			return cmd
		}
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}

	switch s.mode {
	case "choose":
		switch key.String() {
		case "up", "k":
			if s.cursor > 0 {
				s.cursor--
			}
		case "down", "j":
			if s.cursor < len(s.pools) {
				s.cursor++
			}
		case "s":
			return goNext
		case "b", "esc":
			return goBack
		case "enter":
			if s.err != nil || s.cursor == len(s.pools) {
				return goNext // skip row (or nothing listable)
			}
			s.deps.Setup.NodePool = s.pools[s.cursor].Name
			s.mode = "bounds"
			s.focus = 0
			return tea.Batch(s.minIn.Focus(), textinput.Blink)
		}

	case "bounds":
		switch key.String() {
		case "esc":
			s.mode = "choose"
			s.minIn.Blur()
			s.maxIn.Blur()
			return nil
		case "tab", "down", "up", "shift+tab":
			s.focus = 1 - s.focus
			if s.focus == 0 {
				s.maxIn.Blur()
				return s.minIn.Focus()
			}
			s.minIn.Blur()
			return s.maxIn.Focus()
		case "enter":
			minNodes, err1 := strconv.Atoi(strings.TrimSpace(s.minIn.Value()))
			maxNodes, err2 := strconv.Atoi(strings.TrimSpace(s.maxIn.Value()))
			if err1 != nil || err2 != nil || minNodes < 0 || maxNodes < max(minNodes, 1) {
				return nil
			}
			st := s.deps.Setup
			st.AutoscaleMin, st.AutoscaleMax = minNodes, maxNodes
			s.mode = "exec"
			s.comp = newExecComp(s.deps.Runner, s.deps.Builder.EnableAutoscaling(st), nil, s.deps.LogPath)
			return s.comp.start()
		}
		if s.focus == 0 {
			var cmd tea.Cmd
			s.minIn, cmd = s.minIn.Update(msg)
			return cmd
		}
		var cmd tea.Cmd
		s.maxIn, cmd = s.maxIn.Update(msg)
		return cmd

	case "exec":
		switch key.String() {
		case "enter":
			if s.comp.ok() {
				s.deps.Setup.AutoscaleEnabled = true
				return goNext
			}
		case "r":
			if s.comp.failed != nil {
				return s.comp.restart()
			}
		case "s":
			if s.comp.failed != nil {
				return goNext
			}
		}
	}
	return nil
}

func (s *autoscalingScreen) View(w int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render("Configure autoscaling") + "\n")
	b.WriteString(theme.Subtle.Render("Optional: let GKE grow and shrink the Substrate node pool with demand.") + "\n\n")

	switch s.mode {
	case "loading":
		b.WriteString(theme.Accent.Render("  Loading node pools…"))

	case "choose":
		if s.err != nil {
			b.WriteString(theme.Warning.Render("  Could not list node pools: "+s.err.Error()) + "\n")
			b.WriteString(theme.Subtle.Render("  Press [enter] or [s] to skip this step.") + "\n")
			break
		}
		for i, p := range s.pools {
			status := ""
			if p.Autoscaled {
				status = theme.Good.Render(" (autoscaling already on)")
			}
			row := fmt.Sprintf("[%d] Enable autoscaling on %s  (%s)%s", i+1, p.Name, p.MachineType, status)
			if i == s.cursor {
				b.WriteString(theme.Selected.Render(" "+row+" ") + "\n")
			} else {
				b.WriteString(theme.Subtle.Render("  "+row) + "\n")
			}
		}
		if len(s.pools) == 0 {
			b.WriteString(theme.Warning.Render("  No node pool here is eligible for autoscaling.") + "\n")
		}
		for _, p := range s.system {
			b.WriteString(theme.Subtle.Render(fmt.Sprintf("    %s  (%s) — system pool, managed by setup-gcp", p.Name, p.MachineType)) + "\n")
		}
		skipRow := fmt.Sprintf("[%d] Skip — keep a fixed node count", len(s.pools)+1)
		if s.cursor == len(s.pools) {
			b.WriteString(theme.Selected.Render(" "+skipRow+" ") + "\n")
		} else {
			b.WriteString(theme.Subtle.Render("  "+skipRow) + "\n")
		}

	case "bounds":
		b.WriteString(theme.AccentPanel.Width(min(w-4, 50)).Render(
			theme.Title.Render("Node pool: "+s.deps.Setup.NodePool)+"\n\n"+
				"min nodes"+s.minIn.View()+"\n"+
				"max nodes"+s.maxIn.View()) + "\n")

	case "exec":
		b.WriteString(s.comp.view(w))
		if s.comp.ok() {
			b.WriteString("\n" + theme.Good.Render("Autoscaling enabled. Press [enter] to continue."))
		}
	}
	return b.String()
}

// ─── Deploy a demo workload ────────────────────────────────────────────────

type demoScreen struct {
	deps   *Deps
	cursor int
	comp   *execComp
}

func newDemoScreen(deps *Deps) *demoScreen { return &demoScreen{deps: deps} }

func (s *demoScreen) Init() tea.Cmd      { return nil }
func (s *demoScreen) CapturesText() bool { return false }
func (s *demoScreen) logComp() *execComp { return s.comp }

func (s *demoScreen) Hints() []Hint {
	if s.comp != nil {
		if s.comp.ok() {
			return []Hint{{"enter", "continue"}}
		}
		if s.comp.failed != nil {
			return []Hint{{"r", "retry"}, {"s", "skip"}}
		}
		return nil
	}
	return []Hint{{"1/2", "choose"}, {"enter", "confirm"}, {"b", "back"}}
}

func (s *demoScreen) Update(msg tea.Msg) tea.Cmd {
	if s.comp != nil {
		if cmd, handled := s.comp.update(msg); handled {
			return cmd
		}
		if key, ok := msg.(tea.KeyMsg); ok {
			switch key.String() {
			case "enter":
				if s.comp.ok() {
					s.deps.Setup.DemoDeployed = true
					return goNext
				}
			case "r":
				if s.comp.failed != nil {
					return s.comp.restart()
				}
			case "s":
				if s.comp.failed != nil {
					return goNext
				}
			}
		}
		return nil
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	switch key.String() {
	case "1", "up", "k":
		s.cursor = 0
	case "2", "down", "j":
		s.cursor = 1
	case "b", "esc":
		return goBack
	case "enter":
		if s.cursor == 1 {
			return goNext
		}
		s.comp = newExecComp(s.deps.Runner, s.deps.Builder.DeployDemo(s.deps.Setup, "counter"), nil, s.deps.LogPath)
		return s.comp.start()
	}
	return nil
}

func (s *demoScreen) View(w int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render("Deploy a demo workload") + "\n")
	b.WriteString(theme.Subtle.Render("The counter demo gives you a WorkerPool and an ActorTemplate to poke at.") + "\n\n")

	if s.comp != nil {
		b.WriteString(s.comp.view(w))
		if s.comp.ok() {
			b.WriteString("\n" + theme.Good.Render("Counter demo deployed. Press [enter] to continue."))
		}
		return b.String()
	}

	deployOpt := "[1] Deploy the counter demo (gVisor · WorkerPool + ActorTemplate)"
	if s.deps.Setup.MicroVMActive() {
		deployOpt = "[1] Deploy the counter-microvm demo (micro-VM · WorkerPool + ActorTemplate)"
	}
	options := []string{
		deployOpt,
		"[2] Skip — I'll deploy my own workloads",
	}
	for i, opt := range options {
		if i == s.cursor {
			b.WriteString(theme.Selected.Render(" "+opt+" ") + "\n")
		} else {
			b.WriteString(theme.Subtle.Render("  "+opt) + "\n")
		}
	}
	// The demo pulls its workload image from the control plane's registry and
	// tag, and releases do not publish demo images (see snapshot.ReleaseRepo).
	if s.deps.Setup.ImageRepo == snapshot.ReleaseRepo {
		b.WriteString("\n" + theme.Warning.Render(
			"Releases don't publish the counter demo's image, so deploying it from\n"+
				snapshot.ReleaseRepo+" fails. Skip it, or install with images built\n"+
				"from source to run the demo."))
	}
	return b.String()
}

// ─── Complete ──────────────────────────────────────────────────────────────

// SandboxSummary describes the runtime this install ended up with. The choice
// and the staging are deliberately separate facts: the wizard has to ask which
// runtime you want before it can act on the answer, and the step that acts on
// it can still be skipped or fail, so a Setup can name micro-VM without having
// staged anything. Reporting only SandboxClass would claim an install that did
// not happen.
func SandboxSummary(st *state.Setup) string {
	switch {
	case !st.MicroVM():
		return "gVisor"
	case st.MicroVMDeployed:
		return "micro-VM  · assets staged, SandboxConfig applied"
	default:
		return "micro-VM  · chosen, but assets were not staged"
	}
}

// FilestoreSummary describes what the optional Filestore step did. A run
// that failed and was skipped from the failure is reported as failed, not
// skipped: it may have left an IAM grant or a half-applied
// gcp-filestore-csi-driver namespace behind, which a skip never does.
func FilestoreSummary(st *state.Setup) string {
	switch {
	case st.FilestoreCSIDeployed:
		return "installed"
	case st.FilestoreCSIFailed:
		return "failed  · skipped after the error; see the log"
	default:
		return "skipped"
	}
}

// DemoName returns the counter demo variant that applies to this install.
func DemoName(st *state.Setup) string {
	if st.MicroVMActive() {
		return "counter-microvm"
	}
	return "counter"
}

// DemoSummary names the counter demo variant that was deployed.
func DemoSummary(st *state.Setup) string {
	if !st.DemoDeployed {
		return "skipped"
	}
	return DemoName(st) + " demo deployed"
}

type completeScreen struct {
	deps *Deps
	comp *execComp
}

func newCompleteScreen(deps *Deps) *completeScreen { return &completeScreen{deps: deps} }

func (s *completeScreen) Init() tea.Cmd      { return nil }
func (s *completeScreen) CapturesText() bool { return false }
func (s *completeScreen) logComp() *execComp { return s.comp }

func (s *completeScreen) Hints() []Hint {
	if s.comp == nil && !s.deps.Setup.Upgrade {
		return []Hint{{"y", "verify the install"}, {"enter/q", "finish"}}
	}
	return []Hint{{"enter/q", "finish"}}
}

func (s *completeScreen) Update(msg tea.Msg) tea.Cmd {
	if s.comp != nil {
		if cmd, handled := s.comp.update(msg); handled {
			if s.comp.ok() {
				s.deps.Setup.Verified = true
			}
			return cmd
		}
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		switch key.String() {
		case "y":
			if s.comp == nil && !s.deps.Setup.Upgrade {
				s.comp = newExecComp(s.deps.Runner, s.deps.Builder.Verify(s.deps.Setup), nil, s.deps.LogPath)
				return s.comp.start()
			}
		case "enter", "q":
			return doQuit
		}
	}
	return nil
}

// routerAuthDoc is what a terminal shows for the hyperlink to the router's
// documentation. Short enough not to wrap in the panel at 80 columns:
// wrapped, a hyperlink is re-opened on every line and freeze shows the text
// alone, so a long label only looks worse. A terminal without hyperlinks
// shows the label with nothing behind it, which the remark after it covers.
const routerAuthDoc = "router README § client authentication"

func (s *completeScreen) View(w int) string {
	st := s.deps.Setup
	var b strings.Builder
	if st.Upgrade {
		b.WriteString(theme.Good.Render("● UPGRADE PREPARED") + "\n\n")
		b.WriteString(handOver(s.deps, w))
		return b.String()
	}
	b.WriteString(theme.Good.Render("● SUBSTRATE IS ON") + "\n\n")

	rows := [][2]string{
		{"project", st.ProjectID},
		{"cluster", st.ClusterName + " (" + st.Zone + ")" + map[bool]string{true: "  · created by this run", false: ""}[st.ClusterIsNew]},
		{"sandbox", SandboxSummary(st)},
		{"bucket", "gs://" + st.BucketName},
		{"images", st.ImageSummary()},
		{"filestore", FilestoreSummary(st)},
		{"autoscale", map[bool]string{true: fmt.Sprintf("on (%d–%d nodes, %s)", st.AutoscaleMin, st.AutoscaleMax, st.NodePool), false: "off"}[st.AutoscaleEnabled]},
		{"demo", DemoSummary(st)},
	}
	// Each row hangs under its own value: a bucket name wider than the panel
	// was wrapping back into the key column. The key column is ten wide —
	// the widest key is nine — because the eleventh column is the one the
	// longest default bucket name ("gs://" plus maxBucketNameLength) needs
	// to stay on one line at 110 columns.
	panelW := min(w-4, 76)
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = hangingIndent(fmt.Sprintf("%-10s", r[0]), r[1], panelW-2)
	}
	b.WriteString(theme.Panel.Width(panelW).Render(strings.Join(lines, "\n")) + "\n")

	if s.comp != nil {
		b.WriteString("\n" + s.comp.view(w) + "\n")
	} else {
		b.WriteString("\n" + theme.Subtle.Render("Press [y] to run `kubectl get pods -n ate-system` and see it live.") + "\n")
	}

	panelWidth := min(w-4, 92)
	textW := max(panelWidth-4, 20)
	// Commands break at their flags with continuations, as the guard's
	// cleanup command does, so a copied one still runs. One the panel cannot
	// hold even so — the managed kubectl-ate install carries a URL and a
	// commit, each a word wider than the panel at 80 columns — is not
	// shown broken; the exit summary prints every command in full.
	command := func(cmd string) string {
		lines := shellLines(cmd, textW)
		for _, l := range lines {
			if lipgloss.Width(l) > textW {
				return theme.Subtle.Render("(printed in full when you exit)")
			}
		}
		return theme.CommandLine.Render(strings.Join(lines, "\n"))
	}
	lead, demo := s.deps.Builder.NextSteps(st)
	next := theme.Title.Render("Next steps")
	if lead != "" {
		next += "\n" + command(lead)
	}
	if st.DemoDeployed {
		intro := "then, to try the " + DemoName(st) + " demo:"
		if lead == "" {
			intro = "To try the " + DemoName(st) + " demo:"
		}
		next += "\n" + theme.Subtle.Render(intro)
		for _, cmd := range demo {
			next += "\n" + command(cmd)
		}
	}
	if !st.NoAtenetRouter {
		// Wrapped to the panel, or Bubble Tea's renderer cuts it at the edge.
		next += "\n" + theme.Subtle.Width(textW).Render(s.deps.Builder.RouterNoteLead(st))
		// The link on a line of its own, as a terminal hyperlink: the full URL
		// is longer than the panel and, wrapped, split at every slash and hyphen
		// into something no terminal could open. The exit summary prints it in
		// full.
		next += "\n" + theme.Subtle.Render(termenv.Hyperlink(s.deps.Builder.RouterAuthURL(), routerAuthDoc)) + theme.Fainted.Render(" (full link printed on exit)")
	}
	for _, note := range snapshot.SkippedGatewayNotes(st) {
		next += "\n" + theme.Subtle.Width(textW).Render(note)
	}
	b.WriteString("\n" + theme.AccentPanel.Width(panelWidth).Render(next))
	return b.String()
}
