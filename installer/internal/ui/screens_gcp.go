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
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/ai-on-gke/substrate-gke/installer/internal/doctor"
	"github.com/ai-on-gke/substrate-gke/installer/internal/gcp"
	"github.com/ai-on-gke/substrate-gke/installer/internal/snapshot"
	"github.com/ai-on-gke/substrate-gke/installer/internal/state"
	"github.com/ai-on-gke/substrate-gke/installer/internal/theme"
)

// ─── Choose your GCP project ───────────────────────────────────────────────

type field struct {
	label string
	input textinput.Model
	// set writes the submitted value into Setup.
	set func(st *state.Setup, v string)
	// check, when set, returns why the submitted value cannot be used, or ""
	// when it can. It runs before anything reaches the network.
	check func(v string) string
}

type prefillMsg struct {
	owner   *projectScreen
	project string
}

type projValidMsg struct {
	owner *projectScreen
	// seq is the submit this answers; see projectScreen.validateSeq.
	seq    int
	number string
	err    error
	// billingOff and apiOff are set when the project provably has no
	// billing account or has GKEService disabled; probeErr means one of
	// those probes could not run, which proves neither.
	billingOff bool
	apiOff     bool
	probeErr   error
	// missing are bootstrap permissions the credentials provably lack;
	// permErr means the permission probe itself could not run.
	missing []gcp.RequiredPermission
	permErr error
	// docker are the docker checks that failed, when the install builds an
	// image with docker; see dockerProblem. dockerRegistry is the registry
	// they checked, and dockerGuessed says its host came from the zone field
	// rather than a registry the user typed; see projectScreen.dockerRegistry.
	docker         []failedCheck
	dockerRegistry string
	dockerGuessed  bool
	// channel is why GKE would refuse the new-cluster version on the chosen
	// channel, or ""; see channelProblem. versionWrong says the version is
	// the field to fix, and channelPair is the pair that was checked.
	channel      string
	versionWrong bool
	channelPair  string
}

// failedCheck is a doctor check that did not pass, with what it found.
type failedCheck struct {
	name string
	res  doctor.Result
}

type projectScreen struct {
	deps            *Deps
	fields          []field
	repositoryField int
	focus           int
	validating      bool
	// checkingDocker is set while validation also runs the docker checks,
	// so a slow docker is not taken for a slow gcloud.
	checkingDocker bool
	errText        string
	// permAcked is set once a permission problem has been shown, so the next
	// enter proceeds anyway: the probe is advisory (a role might be granted
	// minutes from now), but failing here beats failing mid-bootstrap.
	permAcked bool
	// probeAcked does the same for a billing or API probe that could not
	// run. A project provably without billing or the API is never waved
	// through: the very next screen would fail on it.
	//
	// Both acks hold only for the fields as they were: any edit resets
	// them, so changing the project shows its problems afresh.
	probeAcked bool
	// enableFor is the project [e] would enable GKEService on, set while
	// that offer is on screen; "" when there is no offer. Any edit to the
	// fields withdraws it, so e types normally again.
	enableFor string
	// enabling is the running `gcloud services enable`, nil otherwise.
	enabling *execComp
	// checkingEnable is set while a failed enable's cause is looked into;
	// see enableChecked. checkCancel abandons that check (esc, or leaving
	// the screen), checkSeq tells its result from an abandoned one's, and
	// checkPending is the failure being looked into, shown from gcloud's
	// text alone if the check is abandoned.
	checkingEnable bool
	checkCancel    context.CancelFunc
	checkSeq       int
	checkPending   enableCheckedMsg
	// billingCheck asks whether a project has billing. It is the gcp
	// client's BillingEnabled; tests swap in fixed answers.
	billingCheck func(ctx context.Context, projectID string) (bool, error)
	// projectNumber resolves the project ID, the first call a submit makes.
	// It is the gcp client's ProjectNumber; tests swap in one that blocks.
	projectNumber func(ctx context.Context, projectID string) (string, error)
	// validateCancel abandons a running submit's checks (esc, or leaving
	// the screen), and validateSeq tells its result from an abandoned
	// one's, which must not advance the wizard.
	validateCancel context.CancelFunc
	validateSeq    int
	// channelAcked is the version/channel pair whose channel problem has
	// been shown, so the next submit with the same pair proceeds. Advisory
	// like the others, and one more reason: the pair only matters if the
	// next screen creates a cluster, and GKE rolls versions out per
	// location, so a user connecting an existing cluster must not be stopped
	// by it. Reset on any edit, like the others, so changing the zone (or
	// anything else) checks again.
	channelAcked string
	// dockerAcked is the guessed registry whose docker problem has been
	// shown, so the next submit with the same registry proceeds even if the
	// checks still fail. The guess can be wrong: connecting an existing
	// cluster in another region changes the host, and provision checks the
	// final one before bootstrap starts. Reset on any edit, like the others.
	dockerAcked string
}

// submitTimeout bounds a submit's checks as a whole. A healthy run takes a
// few seconds; with the network down each gcloud call would otherwise wait
// its own cmdTimeout, one after the other. A var only so tests can shorten
// it.
var submitTimeout = 30 * time.Second

// enableCheckTimeout bounds the billing check after a failed enable. The
// enable often failed because the network is down, and the panel it
// delays used to appear at once.
const enableCheckTimeout = 10 * time.Second

// enableCheckedMsg carries a failed enable and what a fresh billing probe
// then said about the project.
type enableCheckedMsg struct {
	owner     *projectScreen
	seq       int
	projectID string
	cause     string
	billingOn bool
	err       error
}

func newField(label, value, placeholder string, set func(*state.Setup, string)) field {
	in := textinput.New()
	in.SetValue(value)
	in.Placeholder = placeholder
	in.CharLimit = 96
	in.Prompt = "  "
	return field{label: label, input: in, set: set}
}

func newProjectScreen(deps *Deps) *projectScreen {
	st := deps.Setup
	fields := []field{
		newField("GCP project ID", st.ProjectID, "my-project", func(s *state.Setup, v string) { s.ProjectID = v }),
		newField("Cluster location (zone)", st.Zone, "us-west1-c", func(s *state.Setup, v string) { s.Zone = v }),
		newField("Snapshot bucket (leave empty for default)", st.BucketName, "ate-snapshots-<project>-<cluster>-<zone>", func(s *state.Setup, v string) { s.BucketName = v }),
	}
	if st.Track == state.TrackAdvanced {
		fields = append(fields,
			newField("Node machine type", st.MachineType, "c3-standard-4", func(s *state.Setup, v string) { s.MachineType = v }),
			// New clusters only: an existing cluster is always given its own
			// network (see Setup.BootstrapNetwork).
			newField("VPC network (new clusters)", st.Network, "default", func(s *state.Setup, v string) { s.Network = v }),
			newField("VPC subnetwork (new clusters)", st.Subnetwork, "default", func(s *state.Setup, v string) { s.Subnetwork = v }),
			// Only consulted when the run creates a cluster. Offered anyway
			// rather than hidden behind that choice, which is made on the next
			// screen: the fields would have to appear after it, splitting one
			// form into two.
			clusterVersionField(st.ClusterVersion),
			releaseChannelField(st.ReleaseChannel),
			separateSystemNodesField(st.SharedSystemNodes),
		)
		// Only a build from source pushes images anywhere, so only it needs a
		// registry to push them to.
		if !st.Prebuilt() {
			placeholder := "<region>-docker.pkg.dev/<project>/ate-images"
			fields = append(fields,
				newField("Image registry (leave empty for default)", st.KoDockerRepo, placeholder, func(s *state.Setup, v string) { s.KoDockerRepo = v }),
			)
		}
	}
	repositoryField := -1
	if st.Track == state.TrackAdvanced && !st.Prebuilt() {
		repositoryField = len(fields)
		fields = append(fields, newField("Artifact Registry repository (leave empty for default)", st.ArtifactRegistryRepository, "ate-images", func(s *state.Setup, v string) { s.ArtifactRegistryRepository = v }))
	}
	scr := &projectScreen{deps: deps, fields: fields, repositoryField: repositoryField,
		billingCheck: deps.GCP.BillingEnabled, projectNumber: deps.GCP.ProjectNumber}
	scr.fields[0].input.Focus()
	return scr
}

// separateSystemNodesField is the advanced track's switch for the system
// node pools a new cluster gets (see Setup.SharedSystemNodes). On by default,
// so empty means yes.
func separateSystemNodesField(shared bool) field {
	current := ""
	if shared {
		current = "no"
	}
	f := newField("Separate system nodes (new clusters; yes/no)", current, "yes", func(s *state.Setup, v string) {
		s.SharedSystemNodes = strings.EqualFold(strings.TrimSpace(v), "no")
	})
	f.check = func(v string) string {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "yes", "no":
			return ""
		}
		return "enter yes or no"
	}
	return f
}

// clusterVersionField is the advanced track's version for a cluster the run
// creates. It is validated rather than taken as typed because nothing later
// would catch a bad one: the new-cluster path never passes the cluster
// screen's readiness check, so a release below the floor would be created and
// installed onto without a word. Cleared, it means the default rather than
// "no version", which would hand the choice to GKE's Regular channel, whose
// own default is below the floor.
func clusterVersionField(current string) field {
	f := newField(clusterVersionLabel, current, state.DefaultClusterVersion, func(s *state.Setup, v string) {
		if v == "" {
			v = state.DefaultClusterVersion
		}
		s.ClusterVersion = v
	})
	f.check = clusterVersionProblem
	return f
}

// clusterVersionProblem rejects a version below the supported floor. An empty
// value is the default, and an unreadable one is left for GKE to judge: it
// knows aliases like "latest" that this check does not, and it rejects a
// version that does not exist with a clearer error than ours.
func clusterVersionProblem(v string) string {
	if v == "" || (gcp.Cluster{MasterVersion: v}).SupportedRelease() {
		return ""
	}
	return fmt.Sprintf("Cluster version %s is below %s, the oldest release Substrate is supported on.", v, gcp.MinSupportedRelease)
}

// maxPoolNameLines caps the node pool names the rejection panel lists. At
// 80×24, beside the sidebar, more lines clamp the panel and cut off the
// remedy below them.
const maxPoolNameLines = 2

// poolNameLines lays out names in at most maxLines lines no wider than width.
// When they do not all fit, as many as do are listed, followed by "and N
// more".
func poolNameLines(names []string, width, maxLines int) []string {
	if lines := wrapNames(names, width); len(lines) <= maxLines {
		return lines
	}
	for shown := len(names) - 1; shown > 0; shown-- {
		listed := append(append([]string{}, names[:shown]...), fmt.Sprintf("and %d more", len(names)-shown))
		if lines := wrapNames(listed, width); len(lines) <= maxLines {
			return lines
		}
	}
	return []string{fmt.Sprintf("%d pools", len(names))}
}

// wrapNames joins names with ", " into lines no wider than width, breaking
// only between names. A name wider than width gets a line of its own rather
// than being split, which would make it look like two pools.
func wrapNames(names []string, width int) []string {
	var lines []string
	line := ""
	for i, n := range names {
		item := n
		if i < len(names)-1 {
			item += ","
		}
		switch {
		case line == "":
			line = item
		case lipgloss.Width(line)+1+lipgloss.Width(item) <= width:
			line += " " + item
		default:
			lines = append(lines, line)
			line = item
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// shellLines breaks a command into lines no wider than width, ending every
// line but the last with " \", so the lines can be copied and run as they
// are. Word wrapping broke quoted values at their hyphens instead, and a
// panel re-wrapping a line wider than itself separated an option from its
// value. Lines break between an option and the next; within one only when
// it is wider than width, at its spaces; a single word wider than width
// gets a line of its own.
func shellLines(command string, width int) []string {
	var lines []string
	// A trailing comment goes on its own line above the command: it cannot
	// follow a continuation, and it was wrapping into the command itself.
	if i := commentStart(command); i >= 0 {
		lines = append(lines, strings.TrimSpace(command[i:]))
		command = strings.TrimRight(command[:i], " ")
	}
	// Units are an option with its values ("-a ate-demo-counter",
	// "--project 'p'") or the command's head, so a line never separates an
	// option from its value. A unit wider than the width is the exception,
	// broken at its spaces.
	var units [][]string
	for _, word := range splitOutsideQuotes(command) {
		if len(units) == 0 || (strings.HasPrefix(word, "-") && len(word) > 1) {
			units = append(units, nil)
		}
		units[len(units)-1] = append(units[len(units)-1], word)
	}
	line := ""
	add := func(s string) {
		switch {
		case line == "":
			line = s
		case lipgloss.Width(line)+1+lipgloss.Width(s)+2 <= width: // room for " \\"
			line += " " + s
		default:
			lines = append(lines, line+" \\")
			line = "  " + s
		}
	}
	for _, unit := range units {
		// Room for the continuation indent and " \\" both: a unit that fit
		// only without the indent came out two columns wide.
		if joined := strings.Join(unit, " "); lipgloss.Width(joined)+4 <= width || len(unit) == 1 {
			add(joined)
			continue
		}
		for _, word := range unit {
			add(word)
		}
	}
	return append(lines, line)
}

// commentStart is the index of a trailing " #" comment outside single quotes,
// or -1.
func commentStart(command string) int {
	quoted := false
	for i, r := range command {
		switch {
		case r == '\'':
			quoted = !quoted
		case r == '#' && !quoted && i > 0 && command[i-1] == ' ':
			return i
		}
	}
	return -1
}

// splitOutsideQuotes splits a command at spaces that are not inside single
// quotes, the quoting ShellQuote produces.
func splitOutsideQuotes(command string) []string {
	var words []string
	var word strings.Builder
	quoted := false
	for _, r := range command {
		switch {
		case r == '\'':
			quoted = !quoted
			word.WriteRune(r)
		case r == ' ' && !quoted:
			if word.Len() > 0 {
				words = append(words, word.String())
				word.Reset()
			}
		default:
			word.WriteRune(r)
		}
	}
	if word.Len() > 0 {
		words = append(words, word.String())
	}
	return words
}

// Labels of the new-cluster fields, which submit reads back to ask GKE
// whether the channel carries the version.
const (
	clusterVersionLabel = "Cluster version (new clusters)"
	releaseChannelLabel = "Release channel (new clusters)"
)

// releaseChannelField is the advanced track's channel for a cluster the run
// creates. Cleared, it means the default, as the version field does: an unset
// channel lands the cluster on Regular, which does not carry the default
// version.
func releaseChannelField(current string) field {
	f := newField(releaseChannelLabel, current, state.DefaultReleaseChannel, func(s *state.Setup, v string) {
		if v == "" {
			v = state.DefaultReleaseChannel
		}
		s.ReleaseChannel = strings.ToLower(v)
	})
	f.check = releaseChannelProblem
	return f
}

// releaseChannelProblem rejects what can never work, and leaves the rest to
// GKE's own list of what each channel carries (see channelProblem). Extended
// is refused outright: it does not allow beta APIs, and setup-gcp asks for
// them on every cluster it creates, so it refuses extended itself. "none"
// is not offered either; GKE no longer lets new accounts create a cluster
// outside a channel.
func releaseChannelProblem(v string) string {
	switch strings.ToLower(v) {
	case "", "rapid", "regular", "stable":
		return ""
	case "extended":
		return "The extended channel does not allow the beta APIs setup-gcp turns on for every cluster. Use rapid, regular, or stable."
	}
	return fmt.Sprintf("Release channel %q is not one of rapid, regular, or stable.", v)
}

// channelProblem asks GKE whether the channel carries the version in this
// location, and says so if it does not. Asked rather than worked out, because
// it changes every few weeks: 1.37 is in Rapid alone today and will reach
// Regular in a couple of months. If GKE cannot be asked, nothing is reported;
// the create itself will fail fast with GKE's own message. versionWrong
// reports that no channel offers the version, so the version is the field
// to change rather than the channel.
func channelProblem(ctx context.Context, gc *gcp.Client, project, location, version, channel string) (problem string, versionWrong bool) {
	if version == "" || channel == "" || version == "latest" {
		return "", false
	}
	carried, err := gc.ChannelVersions(ctx, project, location)
	if err != nil {
		// Silent, except when the lookup ran out the submit's deadline:
		// then it says so like every other check (#59), and submitting again
		// goes on as for any other channel warning.
		if timedOut := deadlineHit(ctx, err, "asking GKE which channels offer "+version); timedOut != err {
			return timedOut.Error() + ".", false
		}
		return "", false
	}
	if gcp.ChannelCarries(carried[channel], version) {
		return "", false
	}
	var with []string
	for _, ch := range []string{"rapid", "regular", "stable"} {
		if gcp.ChannelCarries(carried[ch], version) {
			with = append(with, ch)
		}
	}
	if len(with) == 0 {
		return fmt.Sprintf("GKE has no channel that offers version %s in %s.", version, location), true
	}
	verb := "does"
	if len(with) > 1 {
		verb = "do"
	}
	return fmt.Sprintf("The %s channel does not offer version %s in %s; %s %s.", channel, version, location, strings.Join(with, " and "), verb), false
}

// fieldValue returns the trimmed value of the field labeled label, or "" when
// the form has no such field (the quickstart track).
func (s *projectScreen) fieldValue(label string) (string, int) {
	for i, f := range s.fields {
		if f.label == label {
			return strings.TrimSpace(f.input.Value()), i
		}
	}
	return "", -1
}

func (s *projectScreen) Init() tea.Cmd {
	cmds := []tea.Cmd{textinput.Blink}
	if s.fields[0].input.Value() == "" {
		cmds = append(cmds, func() tea.Msg {
			return prefillMsg{s, s.deps.GCP.CurrentProject(context.Background())}
		})
	}
	return tea.Batch(cmds...)
}

// CapturesText is false while the enable, the billing check after a
// failed one, or a submit's checks run: no field takes input then, and the
// app's own keys ([v] log, / commands, ? help) must get through.
func (s *projectScreen) CapturesText() bool {
	return s.enabling == nil && !s.checkingEnable && !s.validating
}

func (s *projectScreen) Hints() []Hint {
	if s.enabling != nil {
		return []Hint{{"esc", "stop waiting"}}
	}
	// The bar only advertises keys Update acts on: during the billing check
	// or a submit's checks that is esc alone.
	if s.checkingEnable || s.validating {
		return []Hint{{"esc", "stop waiting"}}
	}
	if s.enableFor != "" {
		return []Hint{{"e", "enable the GKE API"}, {"enter", "check again"}, {"esc", "back"}}
	}
	return []Hint{{"tab/↓", "next field"}, {"enter", "validate & continue"}, {"esc", "back"}}
}

func (s *projectScreen) setFocus(i int) tea.Cmd {
	// Moving to another field withdraws the [e] offer, like an edit does:
	// otherwise the first e typed there (europe-west1-b, e2-standard-4)
	// would start the enable instead.
	s.enableFor = ""
	s.fields[s.focus].input.Blur()
	s.focus = (i + len(s.fields)) % len(s.fields)
	return s.fields[s.focus].input.Focus()
}

func (s *projectScreen) submit() tea.Cmd {
	pid := strings.TrimSpace(s.fields[0].input.Value())
	if pid == "" {
		s.errText = "A project ID is required."
		return s.setFocus(0)
	}
	for i, f := range s.fields {
		if f.check == nil {
			continue
		}
		if problem := f.check(strings.TrimSpace(f.input.Value())); problem != "" {
			s.errText = problem
			return s.setFocus(i)
		}
	}
	if s.repositoryField >= 0 {
		name := strings.TrimSpace(s.fields[s.repositoryField].input.Value())
		if err := state.ValidateRepositoryName(name); err != nil {
			message := err.Error()
			s.errText = strings.ToUpper(message[:1]) + message[1:] + "."
			return s.setFocus(s.repositoryField)
		}
	}
	s.errText = ""
	s.enableFor = ""
	s.validating = true
	acked := s.permAcked
	st := s.inputSetup(pid)
	var repositoryPermissions []gcp.RequiredPermission
	if st.CreatesArtifactRepository() {
		repositoryPermissions = gcp.RepositoryPermissions
	}
	registry, guessed := s.dockerRegistry(&st)
	s.checkingDocker = registry != ""
	// Only the advanced track can change the version or channel, so only it
	// pays for asking GKE whether they go together. Empty fields mean the
	// defaults, which is what is checked.
	zone, _ := s.fieldValue("Cluster location (zone)")
	version, versionAt := s.fieldValue(clusterVersionLabel)
	channel, _ := s.fieldValue(releaseChannelLabel)
	if version == "" {
		version = state.DefaultClusterVersion
	}
	if channel == "" {
		channel = state.DefaultReleaseChannel
	}
	channel = strings.ToLower(channel)
	pair := version + "/" + channel
	checkChannel := versionAt >= 0 && s.channelAcked != pair
	// One deadline for the whole submit, cancellable with esc: with the
	// network down, each call below would otherwise wait its own
	// cmdTimeout in turn while every key is swallowed.
	s.validateSeq++
	seq := s.validateSeq
	ctx, cancel := context.WithTimeout(context.Background(), submitTimeout)
	s.validateCancel = cancel
	projectNumber := s.projectNumber
	return func() tea.Msg {
		defer cancel()
		msg := projValidMsg{owner: s, seq: seq, channelPair: pair, dockerRegistry: registry, dockerGuessed: guessed}
		// Each submit re-reads ADC: after a PERMISSION_DENIED panel the
		// user may have run `gcloud auth application-default login` as
		// someone else. The probes in this submit still share one fetch.
		// This runs here in the Cmd, never on the Update goroutine.
		s.deps.GCP.ResetToken()
		// The token does not depend on the project: queue its fetch now,
		// so it runs right behind `projects describe` (gcloud processes
		// are serialized, see execx.LockGcloud) and the probes below find
		// it cached instead of paying a cold gcloud spawn in turn.
		go s.deps.GCP.WarmToken(context.Background())
		msg.number, msg.err = projectNumber(ctx, pid)
		msg.err = deadlineHit(ctx, msg.err, "looking up project "+pid)
		// The cluster step lists clusters next, and that fails outright on
		// a project without billing or without the GKE API. Catch both
		// here, where the fix is still one command away.
		if msg.err == nil {
			msg.billingOff, msg.apiOff, msg.probeErr = projectServing(ctx, s.deps.GCP, pid)
			msg.probeErr = deadlineHit(ctx, msg.probeErr, "")
		}
		// No billing or no API blocks the step, and Update then shows
		// that alone, so the checks below would be paid for and thrown
		// away, on every retry.
		blocked := msg.err != nil || msg.billingOff || msg.apiOff
		// Under the same deadline and esc as the rest, and skipped when the
		// project is blocked: get-server-config would fail there too.
		if !blocked && checkChannel {
			msg.channel, msg.versionWrong = channelProblem(ctx, s.deps.GCP, pid, zone, version, channel)
		}
		// Check the bootstrap permissions now rather than failing three
		// screens later, mid-provision. Skipped once acknowledged.
		if !blocked && !acked {
			msg.missing, msg.permErr = s.deps.GCP.MissingPermissions(ctx, pid, repositoryPermissions...)
			msg.permErr = deadlineHit(ctx, msg.permErr, "")
		}
		// Not once the deadline has passed (or esc has cancelled): every
		// docker check would fail at once on the dead context, and Update
		// shows a docker failure ahead of probeErr/permErr, hiding the
		// "timed out" that is the real story.
		if !blocked && registry != "" && ctx.Err() == nil {
			for _, c := range doctor.DockerChecks(registry) {
				if res := c.Run(ctx); res.Status == doctor.Fail {
					msg.docker = append(msg.docker, failedCheck{c.Name, res})
				}
			}
		}
		return msg
	}
}

// deadlineHit says so when err came from the submit's own deadline, so a
// check cut off by submitTimeout reads as that rather than as an API fault
// ("…: context deadline exceeded"). doing names the step when the panel
// showing err does not already (the project lookup's raw error has no
// context of its own); "" leaves just the time. Any other err is returned
// unchanged.
func deadlineHit(ctx context.Context, err error, doing string) error {
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	if doing == "" {
		return fmt.Errorf("timed out after %v: %w", submitTimeout, err)
	}
	return fmt.Errorf("timed out after %v %s: %w", submitTimeout, doing, err)
}

// abandonValidation stops waiting for a submit's checks (esc): they are
// cancelled, their late result is dropped, and the fields are live again.
// esc again then goes back, as usual.
func (s *projectScreen) abandonValidation() {
	if s.validateCancel != nil {
		s.validateCancel()
		s.validateCancel = nil
	}
	s.validateSeq++
	s.validating, s.checkingDocker = false, false
	pid := strings.TrimSpace(s.fields[0].input.Value())
	s.errText = fmt.Sprintf("Stopped validating %s. Press [enter] to check again, or [esc] to go back.", pid)
}

// inputSetup reads the form without committing it before validation succeeds.
func (s *projectScreen) inputSetup(pid string) state.Setup {
	st := *s.deps.Setup
	for _, f := range s.fields {
		f.set(&st, strings.TrimSpace(f.input.Value()))
	}
	st.ProjectID = pid
	return st
}

// dockerRegistry is the registry the docker checks run against, or "" when
// the install builds nothing with docker. guessed reports that it is the
// default Artifact Registry repository, whose host comes from the zone field:
// connecting an existing cluster on the next screen sets the zone to that
// cluster's location, which may be in another region. A failure on a guessed
// host is advisory, and provision checks the final host before bootstrap.
func (s *projectScreen) dockerRegistry(st *state.Setup) (registry string, guessed bool) {
	if s.deps.DryRun || s.deps.Builder == nil {
		return "", false
	}
	if !s.deps.Builder.BuildsWithDocker(st) {
		return "", false
	}
	return st.BuildRepository(), st.CreatesArtifactRepository()
}

// guessedDockerNote follows dockerProblem when the registry's host came from
// the zone field; see projectScreen.dockerRegistry.
const guessedDockerNote = "\nThis host comes from the zone above. If the next step connects a cluster in another region, provision checks that region's host instead. Submit again to continue anyway."

// dockerProblem renders the docker checks that failed. Unlike a permission
// problem it cannot be waved through for a known registry: nothing outside
// this machine is going to fix it, and the build it blocks runs only after the
// control plane is applied. The exception is a registry guessed from the zone
// field (see projectScreen.dockerRegistry), which provision checks again.
func dockerProblem(failed []failedCheck, retryKey string) string {
	var b strings.Builder
	b.WriteString("This substrate builds its envoy-dataplane image with docker buildx, and docker is not ready:\n")
	for _, f := range failed {
		fmt.Fprintf(&b, "  %s: %s\n", f.name, f.res.Detail)
		if f.res.Fix != "" {
			fmt.Fprintf(&b, "    fix: %s\n", f.res.Fix)
		}
	}
	fmt.Fprintf(&b, "Fix them, then press [%s] to check again.", retryKey)
	return b.String()
}

// permProblem renders a missing-permission report (or a probe failure) with
// the fix, ending with the escape hatch: the probe is authoritative about
// today's policy but not about what an admin grants five minutes from now.
func permProblem(projectID string, missing []gcp.RequiredPermission, permErr error) string {
	var b strings.Builder
	if permErr != nil {
		fmt.Fprintf(&b, "Could not verify your IAM permissions on %s:\n%v\n", projectID, permErr)
	} else {
		fmt.Fprintf(&b, "Your application-default credentials lack permissions setup-gcp needs on %s:\n", projectID)
		for _, p := range missing {
			fmt.Fprintf(&b, "  %s — grant %s\n", p.Permission, p.Role)
		}
		fmt.Fprintf(&b, "Grant them with: gcloud projects add-iam-policy-binding %s --member=user:YOU --role=ROLE\n", projectID)
	}
	b.WriteString("Press [enter] again to continue anyway; the provision step may fail.")
	return b.String()
}

// projectServing asks whether projectID has billing and the GKE API on.
// Each probe that could not run adds to probeErr instead of claiming either
// answer. The two probes run concurrently and share the Client's cached
// access token, so together they cost one round trip, not two.
func projectServing(ctx context.Context, gc *gcp.Client, projectID string) (billingOff, apiOff bool, probeErr error) {
	var (
		wg                 sync.WaitGroup
		billingOn, apiOn   bool
		billingErr, apiErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		billingOn, billingErr = gc.BillingEnabled(ctx, projectID)
	}()
	go func() {
		defer wg.Done()
		apiOn, apiErr = gc.ServiceEnabled(ctx, projectID, gcp.GKEService)
	}()
	wg.Wait()
	if billingErr == nil {
		billingOff = !billingOn
	}
	if apiErr == nil {
		apiOff = !apiOn
	}
	return billingOff, apiOff, errors.Join(billingErr, apiErr)
}

// billingProblem renders a project without billing. There is no offer to fix
// it here: linking an account needs the user to pick one, and often a
// billing admin to allow it.
func billingProblem(projectID string, apiOff bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Billing is not enabled on %s; GKE refuses every request without it.\n", projectID)
	b.WriteString(billingFix(projectID))
	if apiOff {
		fmt.Fprintf(&b, "%s is disabled too; once billing is linked, this screen can enable it for you.\n", gcp.GKEService)
	}
	b.WriteString(billingNext)
	return b.String()
}

// billingFix is the fix for a project without billing, shared by every
// panel that reports one so they cannot drift apart.
func billingFix(projectID string) string {
	return fmt.Sprintf("  fix: gcloud billing projects link %s --billing-account=ACCOUNT_ID\n"+
		"   or: https://console.cloud.google.com/billing/linkedaccount?project=%s\n", projectID, projectID)
}

// billingNext closes a billing panel: nothing here can link an account.
const billingNext = "Link an account, then press [enter] to check again."

// apiProblem renders a project with billing but without the GKE API, and
// offers to enable it.
func apiProblem(projectID string) string {
	return fmt.Sprintf("%s is disabled on %s; the cluster step cannot list or create clusters without it.\n"+
		"  fix: %s\n"+
		"Press [e] to enable it now, or [enter] to check again.",
		gcp.GKEService, projectID, gcp.EnableServiceCommand(projectID, gcp.GKEService))
}

// probeProblem renders a billing or API probe that could not run. Like a
// permission probe failure it proves nothing, so a second enter goes on.
func probeProblem(projectID string, err error) string {
	return fmt.Sprintf("Could not verify billing and the GKE API on %s:\n%v\n"+
		"Press [enter] again to continue anyway; the cluster step may fail.", projectID, err)
}

// enableProblem renders a failed `gcloud services enable`, with the fix for
// kind. A project provably without billing never gets here: it takes the
// billingProblem panel instead (see enableChecked).
func enableProblem(projectID, cause string, kind enableFailure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Could not enable %s on %s", gcp.GKEService, projectID)
	if cause != "" {
		b.WriteString(":\n" + cause)
	}
	b.WriteString("\n")
	switch kind {
	case enableFailedBilling:
		fmt.Fprintf(&b, "Billing must be enabled on %s before any API can be.\n", projectID)
		b.WriteString(billingFix(projectID))
		b.WriteString(billingNext)
		return b.String()
	case enableFailedPermission:
		b.WriteString("Enabling it needs serviceusage.services.enable (roles/serviceusage.serviceUsageAdmin).\n")
	}
	fmt.Fprintf(&b, "  fix: %s\n"+
		"Press [e] to try again, or [enter] to check again.", gcp.EnableServiceCommand(projectID, gcp.GKEService))
	return b.String()
}

type enableFailure int

const (
	enableFailedOther enableFailure = iota
	enableFailedPermission
	enableFailedBilling
)

// enableFailureKind sorts a `gcloud services enable` error by its cause.
// gcloud prints the API's status, e.g. "FAILED_PRECONDITION: Billing must
// be enabled for activation of service(s)" or "PERMISSION_DENIED:
// Permission denied to enable service". It matches status names, never
// bare codes like 403: the line often carries operation names and project
// numbers that contain those digits.
//
// billingOn is set when the billing API has confirmed billing is enabled;
// the text is then never read as a billing failure, so a line such as
// "PERMISSION_DENIED: … billing …" is the permission failure it says it is.
func enableFailureKind(cause string, billingOn bool) enableFailure {
	lower := strings.ToLower(cause)
	switch {
	case !billingOn && strings.Contains(lower, "billing"):
		return enableFailedBilling
	case strings.Contains(cause, "PERMISSION_DENIED"), strings.Contains(lower, "permission denied"):
		return enableFailedPermission
	}
	return enableFailedOther
}

// enable runs `gcloud services enable` for the offered project.
func (s *projectScreen) enable() tea.Cmd {
	s.errText = ""
	s.enabling = newExecComp(s.deps.Runner, gcp.EnableService(s.enableFor, gcp.GKEService), nil, s.deps.LogPath)
	return s.enabling.start()
}

// enableDone routes the finished enable: on success every check runs again,
// so the screen advances only once the whole project validates. On failure
// it asks the billing API whether billing is why, rather than guessing from
// gcloud's text; enableChecked then picks the panel.
func (s *projectScreen) enableDone() tea.Cmd {
	comp := s.enabling
	s.enabling = nil
	if comp.failed == nil {
		return s.submit()
	}
	cause := comp.cause
	if cause == "" {
		cause = comp.failed.Error()
	}
	pid := s.enableFor
	s.validating, s.checkingEnable = true, true
	s.checkSeq++
	ctx, cancel := context.WithTimeout(context.Background(), enableCheckTimeout)
	s.checkCancel = cancel
	pending := enableCheckedMsg{owner: s, seq: s.checkSeq, projectID: pid, cause: cause}
	s.checkPending = pending
	check := s.billingCheck
	return func() tea.Msg {
		defer cancel()
		m := pending
		m.billingOn, m.err = check(ctx, pid)
		return m
	}
}

// abandonCheck stops waiting for the billing check (esc): the failure is
// shown at once from gcloud's text alone, as when the probe cannot answer,
// and the check's late result is dropped.
func (s *projectScreen) abandonCheck() {
	m := s.checkPending
	m.err = context.Canceled
	s.enableChecked(m)
}

// enableChecked shows a failed enable once the billing probe has answered.
//
//   - Billing provably off: the billing panel, as on submit. [e] is
//     withdrawn: no enable can work until an account is linked.
//   - Billing provably on: gcloud's text is read for the permission case
//     only; anything else gets the cause and the manual command.
//   - The probe could not answer: gcloud's text is the only evidence left,
//     so a billing precondition in it still gets the billing fix. This is
//     the case [e] is offered in without a billing answer (probeErr on
//     submit), so it is where a billing failure is most likely, and
//     dropping the fallback would show a generic panel for it.
func (s *projectScreen) enableChecked(m enableCheckedMsg) {
	s.validating, s.checkingEnable = false, false
	if s.checkCancel != nil {
		s.checkCancel()
		s.checkCancel = nil
	}
	if m.err == nil && !m.billingOn {
		s.enableFor = ""
		s.errText = billingProblem(m.projectID, true)
		return
	}
	kind := enableFailureKind(m.cause, m.err == nil)
	s.errText = enableProblem(m.projectID, m.cause, kind)
	if kind == enableFailedBilling {
		// Only when the probe could not answer. The billing panel says
		// to link an account and press enter: another enable would
		// fail the same way.
		s.enableFor = ""
	}
}

// Stop cancels an enable, the billing check after one, or a submit's
// checks, still running when the wizard leaves the screen.
func (s *projectScreen) Stop() {
	if s.enabling != nil {
		s.enabling.stop()
	}
	if s.checkCancel != nil {
		s.checkCancel()
	}
	if s.validateCancel != nil {
		s.validateCancel()
	}
}

// logComp exposes the running enable, so [l]/[v] show its live output.
func (s *projectScreen) logComp() *execComp { return s.enabling }

func (s *projectScreen) Update(msg tea.Msg) tea.Cmd {
	if s.enabling != nil {
		if cmd, handled := s.enabling.update(msg); handled {
			if s.enabling.finished {
				return s.enableDone()
			}
			return cmd
		}
	}
	switch m := msg.(type) {
	case prefillMsg:
		if m.owner == s && s.fields[0].input.Value() == "" {
			s.fields[0].input.SetValue(m.project)
		}
		return nil

	case enableCheckedMsg:
		// A result for a check that was abandoned (esc) comes too late.
		if m.owner == s && s.checkingEnable && m.seq == s.checkSeq {
			s.enableChecked(m)
		}
		return nil

	case projValidMsg:
		// A result for a submit that was abandoned (esc) or superseded
		// must not advance the wizard or replace the panel.
		if m.owner != s || m.seq != s.validateSeq {
			return nil
		}
		if s.validateCancel != nil {
			s.validateCancel()
			s.validateCancel = nil
		}
		s.validating = false
		pid := strings.TrimSpace(s.fields[0].input.Value())
		if m.err != nil {
			s.errText = m.err.Error()
			return nil
		}
		// Billing and the API first: nothing after them works without
		// them, and neither can be waved through.
		if m.billingOff {
			s.errText = billingProblem(pid, m.apiOff)
			return nil
		}
		if m.apiOff {
			s.enableFor = pid
			s.errText = apiProblem(pid)
			return nil
		}
		if len(m.docker) > 0 && !(m.dockerGuessed && s.dockerAcked == m.dockerRegistry) {
			s.errText = dockerProblem(m.docker, "enter")
			if m.dockerGuessed {
				s.dockerAcked = m.dockerRegistry
				s.errText += guessedDockerNote
			}
			return nil
		}
		if m.probeErr != nil && !s.probeAcked {
			s.probeAcked = true
			s.errText = probeProblem(pid, m.probeErr)
			return nil
		}
		if m.channel != "" {
			s.channelAcked = m.channelPair
			s.errText = m.channel + " That only matters if the next step creates a cluster; submit again to continue anyway."
			label := releaseChannelLabel
			if m.versionWrong {
				label = clusterVersionLabel
			}
			_, at := s.fieldValue(label)
			return s.setFocus(at)
		}
		if len(m.missing) > 0 || m.permErr != nil {
			s.permAcked = true
			s.errText = permProblem(pid, m.missing, m.permErr)
			return nil
		}
		st := s.deps.Setup
		for _, f := range s.fields {
			f.set(st, strings.TrimSpace(f.input.Value()))
		}
		st.ProjectNumber = m.number
		return goNext

	case tea.KeyMsg:
		if s.checkingEnable {
			// esc stops waiting for the billing check and shows the
			// failure from gcloud's text; nothing else is live.
			if m.String() == "esc" {
				s.abandonCheck()
			}
			return nil
		}
		if s.validating {
			// esc stops waiting for the checks; a second esc goes back.
			if m.String() == "esc" {
				s.abandonValidation()
			}
			return nil
		}
		if s.enabling != nil {
			// Only esc gets through: it abandons the wait, not the
			// operation, which gcloud may already have started server-side.
			if m.String() == "esc" {
				s.enabling.stop()
				s.enabling = nil
				s.errText = fmt.Sprintf("Stopped waiting for %s to enable. Press [enter] to check again.", gcp.GKEService)
			}
			return nil
		}
		switch m.String() {
		case "esc":
			return goBack
		case "tab", "down":
			return s.setFocus(s.focus + 1)
		case "shift+tab", "up":
			return s.setFocus(s.focus - 1)
		case "enter":
			if s.focus < len(s.fields)-1 {
				return s.setFocus(s.focus + 1)
			}
			return s.submit()
		case "e":
			if s.enableFor != "" {
				return s.enable()
			}
		}
		// Editing a field withdraws the offer: it was for the project as
		// validated, and e has to type again. It also re-arms the
		// advisory warnings: "continue anyway" was said about the project
		// as it was, and must not wave a different one through.
		s.enableFor = ""
		s.probeAcked = false
		s.permAcked = false
		s.channelAcked = ""
		s.dockerAcked = ""
		var cmd tea.Cmd
		s.fields[s.focus].input, cmd = s.fields[s.focus].input.Update(msg)
		return cmd
	}

	var cmd tea.Cmd
	s.fields[s.focus].input, cmd = s.fields[s.focus].input.Update(msg)
	return cmd
}

func (s *projectScreen) View(w int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render("Choose your GCP project") + "\n")
	b.WriteString(theme.Subtle.Render("Where the cluster, snapshot bucket, and images will live.") + "\n\n")

	for i, f := range s.fields {
		label := theme.Subtle
		if i == s.focus {
			label = theme.Title
		}
		b.WriteString(label.Render("  "+f.label) + "\n")
		b.WriteString(f.input.View() + "\n")
	}

	b.WriteString("\n")
	switch {
	case s.enabling != nil:
		b.WriteString(theme.Accent.Render(fmt.Sprintf("Enabling %s on %s… (this can take a minute or two)", gcp.GKEService, s.enableFor)) + "\n\n")
		b.WriteString(s.enabling.view(w))
	case s.checkingEnable:
		b.WriteString(theme.Accent.Render(fmt.Sprintf("Enabling %s failed; checking billing on %s…", gcp.GKEService, s.enableFor)))
	case s.validating && s.checkingDocker:
		b.WriteString(theme.Accent.Render("Validating project, billing and APIs with gcloud and checking Docker…"))
	case s.validating:
		b.WriteString(theme.Accent.Render("Validating project, billing and APIs with gcloud…"))
	case s.errText != "":
		b.WriteString(theme.ErrorPanel.Width(min(w-4, 90)).Render(theme.Bad.Render(s.errText)))
	default:
		b.WriteString(theme.Subtle.Render("On submit the project is validated, and billing and the GKE API are checked."))
	}
	return b.String()
}

// ─── Connect your cluster ──────────────────────────────────────────────────

type clustersMsg struct {
	owner    *clusterScreen
	clusters []gcp.Cluster
	err      error
}

type clusterScreen struct {
	deps     *Deps
	loading  bool
	err      error
	clusters []gcp.Cluster
	cursor   int
	// mode: "list", "name" (new-cluster name input), "probing" (checking
	// cluster for existing install), "installed" (cluster already runs
	// Substrate), "partial" (ate-system namespace without atelet),
	// "teardown-confirm"/"teardown" (deleting the control plane so the
	// install can continue here), "confirm" (incompatible cluster chosen).
	mode      string
	nameInput textinput.Model
	// confirmInput takes the cluster name that confirms a teardown.
	confirmInput     textinput.Model
	comp             *execComp
	parsed           bool
	installedVersion string
	// probed caches results per cluster, so browsing back and forth does not
	// pay the multi-second gcloud+kubectl round trip again. [r] re-probes.
	probed map[string]snapshot.InstalledProbe
	// bgPending marks clusters whose background probe is still in flight,
	// rendered as a "checking" note on the row until the result (or a
	// silent failure) lands.
	bgPending map[string]bool
}

func newClusterScreen(deps *Deps) *clusterScreen {
	in := textinput.New()
	in.SetValue(deps.Setup.ClusterName)
	in.CharLimit = 40
	in.Prompt = "  "
	return &clusterScreen{deps: deps, loading: true, mode: "list", nameInput: in,
		probed: map[string]snapshot.InstalledProbe{}, bgPending: map[string]bool{}}
}

// bgProbeMsg carries one background probe's verdict back to its screen.
type bgProbeMsg struct {
	owner *clusterScreen
	key   string
	res   snapshot.InstalledProbe
	err   error
}

// bgProbes probes the substrate-ready clusters in the background, one
// command per cluster: the list renders immediately and each row picks up
// its install badge as its result lands. The Runner runs them one at a time
// (gcloud cannot overlap itself, see execx.LockGcloud), so a foreground
// probe of the selection queues behind the ones already started.
// Only ready clusters — the others cannot take an install, so their state
// decides nothing — and a probe that fails (say, kubectl cannot reach the
// cluster) just leaves its row unbadged; selecting it still runs the
// foreground probe with its retry and continue-anyway paths.
func (s *clusterScreen) bgProbes() tea.Cmd {
	var cmds []tea.Cmd
	for _, c := range s.clusters {
		key := c.Name + "/" + c.Location
		if !c.SubstrateReady() || s.bgPending[key] {
			continue
		}
		if _, ok := s.probed[key]; ok {
			continue
		}
		s.bgPending[key] = true
		spec := snapshot.CheckInstalled(s.deps.Setup.ProjectID, c.Name, c.Location, s.deps.Setup.ForceDNSEndpoint || c.UsesDNSEndpoint())
		cmds = append(cmds, func() tea.Msg {
			var lines []string
			for ev := range s.deps.Runner.Start(context.Background(), spec) {
				if ev.Line != "" {
					lines = append(lines, ev.Line)
				}
				if ev.Done && ev.Err != nil {
					return bgProbeMsg{owner: s, key: key, err: ev.Err}
				}
			}
			res, err := snapshot.ParseInstalled(lines)
			return bgProbeMsg{owner: s, key: key, res: res, err: err}
		})
	}
	return tea.Batch(cmds...)
}

func (s *clusterScreen) Init() tea.Cmd {
	s.loading = true
	return func() tea.Msg {
		clusters, err := s.deps.GCP.ListClusters(context.Background(), s.deps.Setup.ProjectID)
		return clustersMsg{s, clusters, err}
	}
}

func (s *clusterScreen) CapturesText() bool {
	return s.mode == "name" || s.mode == "teardown-confirm"
}

func (s *clusterScreen) logComp() *execComp { return s.comp }

func (s *clusterScreen) Hints() []Hint {
	switch s.mode {
	case "name":
		// The bar says what [enter] does: on a listed name it selects that
		// cluster, not create a second one (see Update).
		if text, bad := s.nameProblem(); text != "" && !bad {
			return []Hint{{"enter", "select the existing cluster"}, {"esc", "back to list"}}
		}
		return []Hint{{"enter", "create with this name"}, {"esc", "back to list"}}
	case "probing":
		if s.comp != nil && s.comp.failed != nil {
			// No explicit "v" hint: bottomView appends it whenever the comp
			// has output, and a second copy overflows narrow bottom bars.
			return []Hint{{"r", "retry"}, {"y", "continue without the check"}, {"esc", "back to list"}}
		}
		return []Hint{{"esc", "cancel"}}
	case "installed":
		// Squeezed, the bar hides keys from the right: re-probe goes before
		// the way back, which goes before the destructive one.
		return []Hint{{"t", "tear down and reinstall"}, {"esc", "choose another"}, {"r", "re-probe"}}
	case "partial":
		return []Hint{{"y", "continue"}, {"r", "re-probe"}, {"esc", "choose another"}}
	case "teardown-confirm":
		return []Hint{{"enter", "tear it down"}, {"esc", "back"}}
	case "teardown":
		if s.comp != nil && s.comp.failed != nil {
			return []Hint{{"r", "retry"}, {"esc", "back to list"}}
		}
		return []Hint{{"esc", "cancel"}}
	case "confirm":
		return []Hint{{"esc", "choose another"}}
	}
	// Last, so a squeezed bar drops it first: at 80 columns the list's
	// "more" marker names the key too.
	return []Hint{{"↑/↓", "select"}, {"enter", "confirm"}, {"r", "reload"}, {"b", "back"}, {"G", "new cluster"}}
}

// aboutOne reports whether the screen is showing a panel about the cluster
// under the cursor — the readiness confirmation, the reinstall guard, a
// teardown — rather than the list to choose from.
func (s *clusterScreen) aboutOne() bool {
	switch s.mode {
	case "confirm", "installed", "partial", "teardown-confirm", "teardown":
		return true
	}
	return false
}

// exitNotes leaves the reinstall guard's cleanup commands in the terminal
// when the wizard exits on the guard. The panel's copy is meant to be
// copied, but it sits in a bordered panel and comes out with the border
// characters on every line; after the alt screen closes it can be copied
// clean.
//
// The guard cannot tell who created the cluster: the install it found may
// have been made on a cluster the user brought. So the teardown that keeps
// the cluster comes first, as in the exit summary for an existing cluster:
// the control plane's delete, then the --keep-cluster cleanup (#150). The two
// cleanups that delete the cluster follow in the summary's words and order,
// each saying that it deletes the cluster and every workload on it.
func (s *clusterScreen) exitNotes() []ExitNote {
	sel, ok := s.selected()
	if s.mode != "installed" || !ok {
		return nil
	}
	// No command deletes an image repository: this run did not provision
	// one, and cannot tell what else pushes to it. Nor did this run take the
	// Filestore step, so the complete teardown's lead does not name its
	// service account; teardown.sh deletes the account anyway when an
	// earlier install's Filestore step created it.
	clusterScoped, complete := snapshot.CleanupLeads(sel.Name, false, false)
	project := s.deps.Setup.ProjectID
	// The control plane's teardown names the cluster the guard found, which
	// is not committed to Setup (see choose), so it reads a copy carrying
	// that cluster. A tree the user supplied is where the delete runs from,
	// as in the exit summary.
	found := *s.deps.Setup
	found.ClusterName, found.Zone = sel.Name, sel.Location
	b := s.deps.Builder
	root := ""
	if !b.Managed {
		root = b.Root
	}
	return []ExitNote{{
		Lead: []string{
			fmt.Sprintf("Cluster %s already runs Substrate.", sel.Name),
			"To upgrade it, run the installer again and choose \"Upgrade an installed cluster\".",
			"To remove Substrate and keep the cluster, delete the control plane:",
		},
		Command: b.TeardownCommand(&found, root),
	}, {
		Lead:    snapshot.KeepClusterLead(sel.Name, false),
		Command: snapshot.CleanupCommand(project, sel.Name, sel.Location, "", snapshot.CleanupKeepCluster),
	}, {
		Lead:    append([]string{"Or delete the cluster from GCP, one of two ways:"}, clusterScoped...),
		Command: snapshot.CleanupCommand(project, sel.Name, sel.Location, "", snapshot.CleanupClusterScoped),
	}, {
		Lead:    complete,
		Command: snapshot.CleanupCommand(project, sel.Name, sel.Location, "", snapshot.CleanupComplete),
		Trail:   "(--bucket, in each cleanup-gcp command: the snapshot bucket that install used)",
	}}
}

// nameProblem is what is wrong with the name in the create prompt, shown
// under the input as it is typed: the rule GKE would reject it for (bad, and
// [enter] refuses it — the alternative is bootstrap failing on it minutes
// later), or that a listed cluster already has it (not bad: [enter] then
// selects that cluster, see Update, so the duplicate is visible before it
// is pressed rather than a surprise after).
func (s *clusterScreen) nameProblem() (text string, bad bool) {
	name := strings.TrimSpace(s.nameInput.Value())
	if err := gcp.ValidClusterName(name); err != nil {
		msg := err.Error()
		return strings.ToUpper(msg[:1]) + msg[1:] + ".", true
	}
	for _, c := range s.clusters {
		if c.Name == name {
			return "Already exists in " + c.Location + ": [enter] selects it from the list.", false
		}
	}
	return "", false
}

// selected is the cluster under the cursor, and false on the create-new row.
func (s *clusterScreen) selected() (gcp.Cluster, bool) {
	if s.cursor < 0 || s.cursor >= len(s.clusters) {
		return gcp.Cluster{}, false
	}
	return s.clusters[s.cursor], true
}

// choose is the one place a selection reaches Setup. Everything before it —
// probing included — works off the gcp.Cluster alone, so an aborted
// selection leaves no zone, name, or derived bucket behind to leak into the
// create-new path or a later pick.
func (s *clusterScreen) choose(c gcp.Cluster) tea.Cmd {
	st := s.deps.Setup
	st.SelectCluster(c)
	if err := st.ApplyProjectDefaults(); err != nil {
		s.err = err
		return nil
	}
	return goNext
}

// probe checks the selection for an existing install, from cache when the
// cluster was already probed this visit. A cluster below the floor is not
// probed at all: nothing the probe could learn changes the answer, and the
// guard it would open offers a teardown whose only sequel is the rejection.
func (s *clusterScreen) probe(c gcp.Cluster) tea.Cmd {
	if !c.SubstrateReady() {
		return s.decide(c, snapshot.InstalledProbe{})
	}
	if res, ok := s.probed[c.Name+"/"+c.Location]; ok {
		return s.decide(c, res)
	}
	s.mode, s.parsed = "probing", false
	s.comp = newExecComp(s.deps.Runner, snapshot.CheckInstalled(s.deps.Setup.ProjectID, c.Name, c.Location, s.deps.Setup.ForceDNSEndpoint || c.UsesDNSEndpoint()), nil, s.deps.LogPath)
	return s.comp.start()
}

// decide routes a probe result: a cluster below the floor is rejected
// whatever the probe found, a running install is blocked, a bare ate-system
// namespace (an interrupted install — upstream's deploy is documented safe
// to re-run) asks, and a clean cluster is chosen.
//
// The floor comes first because the guard's remedy — tear Substrate down and
// install here — is refused on a cluster below the floor, so a teardown there
// is the destructive step before the dead end. Seen on a 1.36 control plane
// and on a 1.37 control plane with a 1.36 pool, both running Substrate.
func (s *clusterScreen) decide(c gcp.Cluster, res snapshot.InstalledProbe) tea.Cmd {
	switch {
	case !c.SubstrateReady():
		s.mode = "confirm"
		return nil
	case res.Partial():
		s.mode = "partial"
		return nil
	case res.Installed:
		s.mode, s.installedVersion = "installed", res.Version
		return nil
	}
	return s.choose(c)
}

func (s *clusterScreen) probeDone() tea.Cmd {
	res, err := snapshot.ParseInstalled(s.comp.lines)
	if err != nil {
		s.comp.failed = err
		return nil
	}
	c := s.clusters[s.cursor]
	s.probed[c.Name+"/"+c.Location] = res
	return s.decide(c, res)
}

// reprobe drops the cached result and runs the check again.
func (s *clusterScreen) reprobe() tea.Cmd {
	c := s.clusters[s.cursor]
	delete(s.probed, c.Name+"/"+c.Location)
	return s.probe(c)
}

func (s *clusterScreen) Stop() {
	if s.comp != nil {
		s.comp.stop()
	}
}

func (s *clusterScreen) Update(msg tea.Msg) tea.Cmd {
	if s.comp != nil {
		if cmd, handled := s.comp.update(msg); handled {
			if s.comp.ok() && !s.parsed {
				switch s.mode {
				case "probing":
					s.parsed = true
					return s.probeDone()
				case "teardown":
					// The cluster just changed; the cached verdict did not.
					s.parsed = true
					if s.deps.DryRun {
						// The sim would replay "installed" forever; the
						// simulated teardown's story is a clean cluster.
						c := s.clusters[s.cursor]
						s.probed[c.Name+"/"+c.Location] = snapshot.InstalledProbe{}
						return s.decide(c, snapshot.InstalledProbe{})
					}
					return s.reprobe()
				}
			}
			return cmd
		}
	}

	switch m := msg.(type) {
	case clustersMsg:
		if m.owner != s {
			return nil
		}
		s.loading = false
		// Every mode but the list and the name prompt is about one cluster,
		// read through s.cursor, and a reload can land in any of them (two
		// [r]s in flight). Which reloads are allowed to change the screen
		// depends on what it is doing with that cluster.
		if s.mode != "list" && s.mode != "name" {
			// A probe or teardown is running against the selection, and its
			// completion reads s.clusters[s.cursor]. Swapping the list under
			// it would act on the wrong cluster, or index past the end; and
			// a failed reload is no reason to stop an ate-setup delete
			// mid-flight. The list stays as it was; [r] after it finishes
			// picks up anything new.
			if s.mode == "probing" || s.mode == "teardown" || m.err != nil {
				return nil
			}
			prev, hadSelection := s.selected()
			s.clusters = m.clusters
			s.cursor = len(s.clusters)
			kept := false
			if hadSelection {
				for i, c := range s.clusters {
					if c.Name == prev.Name && c.Location == prev.Location {
						s.cursor, kept = i, true
						break
					}
				}
			}
			switch {
			case !kept:
				s.mode = "list"
			case s.mode == "confirm" && s.clusters[s.cursor].SubstrateReady():
				// The cluster was upgraded out of band between the reloads.
				// The rejection is about a problem the cluster no longer
				// has. Back to the list, where the row now badges ready.
				s.mode = "list"
			}
			return s.bgProbes()
		}
		s.clusters, s.err = m.clusters, m.err
		s.cursor = len(s.clusters) // default to "create new"
		return s.bgProbes()

	case bgProbeMsg:
		if m.owner != s {
			return nil
		}
		delete(s.bgPending, m.key)
		// A foreground probe may have landed first; it is at least as fresh.
		if _, ok := s.probed[m.key]; !ok && m.err == nil {
			s.probed[m.key] = m.res
		}
		return nil

	case tea.KeyMsg:
		key := m.String()
		switch s.mode {
		case "name":
			switch key {
			case "esc":
				s.mode = "list"
				return nil
			case "enter":
				name := strings.TrimSpace(s.nameInput.Value())
				// A name GKE would reject stays on the prompt, which is
				// showing why (nameProblem).
				if _, bad := s.nameProblem(); bad {
					return nil
				}
				// A listed cluster typed by name is still that cluster: it
				// goes through the same probe as a selection, or the guard
				// would be one typed name away from the mixed-version
				// install it exists to prevent.
				for i, c := range s.clusters {
					if c.Name == name {
						s.cursor, s.mode = i, "list"
						return s.probe(c)
					}
				}
				st := s.deps.Setup
				st.NewCluster(name)
				if err := st.ApplyProjectDefaults(); err != nil {
					s.err = err
					return nil
				}
				return goNext
			}
			var cmd tea.Cmd
			s.nameInput, cmd = s.nameInput.Update(msg)
			return cmd

		case "probing":
			switch key {
			case "r":
				if s.comp != nil && s.comp.failed != nil {
					s.parsed = false
					return s.comp.restart()
				}
			case "y":
				// The guard is advisory when the cluster cannot be probed —
				// a private control plane or missing kubectl access must not
				// make a listed cluster permanently unselectable.
				if s.comp != nil && s.comp.failed != nil {
					return s.decide(s.clusters[s.cursor], snapshot.InstalledProbe{})
				}
			case "b", "esc":
				if s.comp != nil {
					s.comp.stop()
				}
				s.mode = "list"
				return nil
			}
			return nil

		case "installed", "partial":
			switch key {
			case "r":
				return s.reprobe()
			case "y":
				if s.mode == "partial" {
					return s.decide(s.clusters[s.cursor], snapshot.InstalledProbe{})
				}
			case "t":
				if s.mode == "installed" {
					s.mode = "teardown-confirm"
					s.confirmInput = newInput("", "")
					return s.confirmInput.Focus()
				}
			case "b", "esc":
				s.mode = "list"
				return nil
			}
			return nil

		case "teardown-confirm":
			switch key {
			case "enter":
				c := s.clusters[s.cursor]
				if strings.TrimSpace(s.confirmInput.Value()) != c.Name {
					return nil
				}
				s.mode, s.parsed = "teardown", false
				s.comp = newExecComp(s.deps.Runner,
					s.deps.Builder.DeleteAteSystem(s.deps.Setup.ProjectID, c.Name, c.Location, s.deps.Setup.ForceDNSEndpoint || c.UsesDNSEndpoint()), nil, s.deps.LogPath)
				return s.comp.start()
			case "esc":
				s.mode = "installed"
				return nil
			}
			var cmd tea.Cmd
			s.confirmInput, cmd = s.confirmInput.Update(msg)
			return cmd

		case "teardown":
			switch key {
			case "r":
				if s.comp != nil && s.comp.failed != nil {
					s.parsed = false
					return s.comp.restart()
				}
			case "b", "esc":
				if s.comp != nil {
					s.comp.stop()
				}
				// The teardown may have half-run; the cached "installed"
				// verdict is the safe answer until the user re-probes.
				s.mode = "list"
				return nil
			}
			return nil

		case "confirm":
			// A rejection, not a question: a cluster below the floor cannot be
			// chosen, and bootstrap would refuse it.
			s.mode = "list"
			return nil
		}

		// list mode
		switch key {
		case "up", "k":
			if s.cursor > 0 {
				s.cursor--
			}
		case "down", "j":
			if s.cursor < len(s.clusters) {
				s.cursor++
			}
		case "G", "end":
			// The create row is the last, and in a busy project it is
			// past the digit keys and, at 80×24, past the window.
			s.cursor = len(s.clusters)
		case "g", "home":
			s.cursor = 0
		case "r":
			return s.Init()
		case "b", "esc", "left":
			return goBack
		case "enter":
			// Not while the list failed to load: the create row would be
			// the only one left, the name prompt is hidden behind the error
			// panel, and its prefilled name may be a cluster that exists —
			// one the list would have caught. [r] reloads.
			if s.loading || s.err != nil {
				return nil
			}
			if s.cursor == len(s.clusters) {
				s.mode = "name"
				return tea.Batch(s.nameInput.Focus(), textinput.Blink)
			}
			return s.probe(s.clusters[s.cursor])
		default:
			// number keys jump: 1..9 select row, matching the prototype.
			if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
				if i := int(key[0] - '1'); i <= len(s.clusters) {
					s.cursor = i
				}
			}
		}
	}
	return nil
}

// clusterRows lays out the cluster list in width columns, one layout for every
// row so the columns line up. The full row is around 100 columns, wider than
// the list gets beside the sidebar at most terminal sizes (about 47 at 80
// columns), and a row too wide is cut at the edge — taking the badge, the part
// the list is for, with it. So the list gives things up in order until every
// row fits: the GKE build suffix on the version, then the long badges, then
// node count, location and version, and only then characters off the end of
// the names, which would make clusters that share a prefix look alike. The
// badges always stay.
func clusterRows(clusters []gcp.Cluster, badges, shorts []string, width int) []string {
	type layout struct {
		short                    bool
		fullVersion              bool
		location, version, nodes bool
	}
	layouts := []layout{
		{false, true, true, true, true},
		{false, false, true, true, true},
		{true, false, true, true, true},
		{true, false, true, true, false},
		{true, false, false, true, false},
		{true, false, false, false, false},
	}
	cells := func(c gcp.Cluster, l layout) []string {
		var out []string
		if l.location {
			out = append(out, c.Location)
		}
		if l.version {
			v := c.MasterVersion
			if !l.fullVersion {
				v, _, _ = strings.Cut(v, "-")
			}
			out = append(out, v)
		}
		if l.nodes {
			nodes := fmt.Sprintf("%d nodes", c.NodeCount)
			if c.NodeCount == 1 {
				nodes = "1 node"
			}
			out = append(out, nodes)
		}
		return out
	}
	numWidth := len(fmt.Sprintf("[%d] ", len(clusters)+1))
	nameWidth := 0
	for _, c := range clusters {
		nameWidth = max(nameWidth, lipgloss.Width(c.Name))
	}
	for li, l := range layouts {
		// The widest each column gets across the list, so every row pads to
		// the same stops.
		var colWidths []int
		badgeWidth := 0
		for k, c := range clusters {
			for ci, cell := range cells(c, l) {
				if ci == len(colWidths) {
					colWidths = append(colWidths, 0)
				}
				colWidths[ci] = max(colWidths[ci], lipgloss.Width(cell))
			}
			b := badges[k]
			if l.short {
				b = shorts[k]
			}
			badgeWidth = max(badgeWidth, lipgloss.Width(b))
		}
		fixed := numWidth + 2 + badgeWidth
		for _, cw := range colWidths {
			fixed += cw + 2
		}
		room := width - fixed
		last := li == len(layouts)-1
		if room < nameWidth && !last {
			continue
		}
		nameCol := min(nameWidth, max(room, 4))
		rows := make([]string, len(clusters))
		for k, c := range clusters {
			num := fmt.Sprintf("[%d] ", k+1)
			row := num + strings.Repeat(" ", numWidth-len(num)) + padTo(truncateTo(c.Name, nameCol), nameCol)
			for ci, cell := range cells(c, l) {
				row += "  " + padTo(cell, colWidths[ci])
			}
			b := badges[k]
			if l.short {
				b = shorts[k]
			}
			rows[k] = row + "  " + b
		}
		return rows
	}
	return nil // not reached: the last layout always returns
}

// padTo pads s with spaces to n columns.
func padTo(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

// truncateTo shortens s to at most n columns, marking the cut with "…".
func truncateTo(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (s *clusterScreen) View(w int) string { return s.ViewSized(w, 0) }

// ViewSized renders the screen to fit h rows, or without a limit when h is
// 0. The list is the part that gives: it shows the window of rows that
// holds the cursor (see listWindow), so the selection and the create row
// can always be seen, and a panel below the list — the name prompt — keeps
// its rows. Before this, a project with 25 clusters at 80×24 showed rows 1
// to 15, the cursor went below them with nothing to say the list went on,
// and the create row could never be seen.
func (s *clusterScreen) ViewSized(w, h int) string {
	var b strings.Builder
	b.WriteString(theme.Title.Render("Connect your cluster") + "\n")
	if s.aboutOne() {
		// The subtitle is about the list, and a panel about one cluster
		// needs its rows: at 80×24 they are the difference between the
		// guard's remedies showing and not.
		b.WriteString("\n")
	} else {
		// Wrapped to the content width: at 80 columns it ran past the edge.
		b.WriteString(theme.Subtle.Width(max(w-2, 20)).Render(fmt.Sprintf("GKE clusters in %s (via `gcloud container clusters list`).", s.deps.Setup.ProjectID)) + "\n\n")
	}

	switch {
	case s.loading:
		b.WriteString(theme.Accent.Render("  Loading clusters…"))
		return b.String()
	case s.err != nil:
		b.WriteString(theme.ErrorPanel.Width(min(w-4, 74)).Render(theme.Bad.Render(s.err.Error()) + "\n" +
			theme.Subtle.Render("Press [r] to retry, or [b] to change project.")))
		return b.String()
	}

	badges := make([]string, len(s.clusters))
	shorts := make([]string, len(s.clusters))
	for i, c := range s.clusters {
		// "substrate-ready" is capability (a supported release on the control
		// plane and every node pool), not install state: what the probe
		// learned about an actual install is its own badge, so a teardown
		// visibly clears it while readiness rightly stays. The rejection panel
		// says which part is below the floor.
		//
		// Each badge has a short form too, for terminals too narrow for the
		// long one (see clusterRows).
		badge := theme.Good.Render(theme.GlyphDone + " substrate-ready")
		short := theme.Good.Render(theme.GlyphDone + " ready")
		if !c.SubstrateReady() {
			badge = theme.Bad.Render(theme.GlyphFail + " needs " + gcp.MinSupportedRelease.String() + "+")
			short = badge
		}
		if res, ok := s.probed[c.Name+"/"+c.Location]; ok && res.Installed {
			label, shortLabel := " · substrate installed", " · installed"
			if res.Partial() {
				label, shortLabel = " · partial install", " · partial"
			}
			badge += theme.Warning.Render(label)
			short += theme.Warning.Render(shortLabel)
		} else if s.bgPending[c.Name+"/"+c.Location] {
			badge += theme.Fainted.Render(" · checking…")
			short += theme.Fainted.Render(" · checking…")
		}
		badges[i], shorts[i] = badge, short
	}
	rows := clusterRows(s.clusters, badges, shorts, w-2)
	rows = append(rows, fmt.Sprintf("[%d] ＋ Create a new cluster (recommended)", len(s.clusters)+1))
	for i, row := range rows {
		if i == s.cursor {
			rows[i] = theme.Selected.Render(" " + row + " ")
		} else {
			rows[i] = theme.Subtle.Render("  " + row)
		}
	}
	cursor := s.cursor
	if s.aboutOne() {
		// A panel about one cluster needs every row the terminal has: at
		// 80×24 the full list leaves it a handful, and the remedy — or the
		// guard's cleanup command — was being clamped away. While one is
		// open the list shrinks to the row it is about.
		rows, cursor = rows[cursor:cursor+1], 0
	}
	// What goes under the list is rendered first: its rows come out of the
	// list's budget, not the clamp, so the name prompt stays on screen.
	tail := s.panelView(w)
	avail := 0
	if h > 0 {
		avail = h - strings.Count(b.String(), "\n") - lipgloss.Height(tail)
	}
	top, size := listWindow(len(rows), cursor, avail)
	if top > 0 {
		b.WriteString(theme.Fainted.Render(fmt.Sprintf("  ↑ %d more", top)) + "\n")
	}
	for _, row := range rows[top : top+size] {
		b.WriteString(row + "\n")
	}
	if below := len(rows) - top - size; below > 0 {
		b.WriteString(theme.Fainted.Render(fmt.Sprintf("  ↓ %d more · [G] create a new cluster", below)) + "\n")
	}
	b.WriteString(tail)
	return b.String()
}

// listWindow picks the rows of a list of total rows to show in avail lines
// so that the cursor's row is one of them: the first row shown and how many.
// When they all fit that is the whole list; avail of 0 or less is no limit.
// Otherwise a line on each side that hides rows goes to a marker saying how
// many, and the window is centred on the cursor, so the list scrolls a row
// at a time once the cursor passes the middle.
func listWindow(total, cursor, avail int) (top, size int) {
	if avail <= 0 || total <= avail {
		return 0, total
	}
	size = max(avail-2, 1)
	top = min(max(cursor-size/2, 0), total-size)
	// Only one side hides rows: its marker's line goes back to the list.
	if top == 0 {
		size = max(avail-1, 1)
	} else if top+size == total {
		size = max(avail-1, 1)
		top = total - size
	}
	return top, size
}

// panelView is what the list's mode puts under it: the name prompt, the
// probe's output, the guards and the rejection, or in list mode the note on
// the version floor.
func (s *clusterScreen) panelView(w int) string {
	var b strings.Builder
	switch s.mode {
	case "name":
		panelW := min(w-4, 60)
		lines := []string{theme.Title.Render("New cluster name"), s.nameInput.View()}
		// The verdict on the name goes right under it, before the note:
		// the panel is clamped from the bottom, and the note is the line
		// to lose.
		if text, bad := s.nameProblem(); text != "" {
			style := theme.Warning
			if bad {
				style = theme.Bad
			}
			lines = append(lines, lipgloss.NewStyle().Width(panelW-2).Render(style.Render(text)))
		}
		lines = append(lines, theme.Subtle.Render("Created in "+s.deps.Setup.Zone+" by setup-gcp in the next step."))
		b.WriteString("\n" + theme.AccentPanel.Width(panelW).Render(strings.Join(lines, "\n")))
	case "probing":
		sel := s.clusters[s.cursor]
		b.WriteString("\n" + theme.Subtle.Render(fmt.Sprintf("Checking %s for existing Substrate installation…", sel.Name)) + "\n\n")
		b.WriteString(s.comp.view(w))
		if s.comp.failed != nil {
			b.WriteString("\n" + theme.Subtle.Render("Could not check the cluster. "+theme.Key.Render("[y]")+" continues without the check;\nonly do that for a cluster you know has no Substrate on it."))
		}
	case "installed":
		sel := s.clusters[s.cursor]
		var verStr string
		if s.installedVersion != "" {
			verStr = fmt.Sprintf(" (version: %s)", s.installedVersion)
		}
		// Wrapped here, to the panel's text width (its width less the
		// padding), rather than broken by hand: hand-broken lines wider than
		// the panel were re-wrapped by it into ragged half-lines, and list
		// items lost their indent.
		//
		// The ways forward come first and the reasoning last: the panel is
		// clamped from the bottom at 110×26 and 80×24, and what has to
		// survive is the safe path, not why it is the safe path. The keys
		// are not repeated — the bottom bar shows them, outside the clamp,
		// and a second copy with its own wording disagreed with it — and
		// neither are the cleanup commands: they took rows the remedies
		// need, and exiting on this panel prints them (exitNotes), where they
		// can be copied without the panel's borders.
		panelW := min(w-4, 88)
		textW := panelW - 2
		para := lipgloss.NewStyle().Width(textW)
		b.WriteString("\n" + theme.ErrorPanel.Width(panelW).Render(strings.Join([]string{
			para.Render(theme.Bad.Render(fmt.Sprintf("Cluster %q already runs Substrate%s.", sel.Name, verStr))),
			"",
			theme.Title.Render("Supported paths forward:"),
			hangingIndent("  1. ", "Upgrade it: exit, run the installer again and choose \"Upgrade an installed cluster\" to follow the rolling upgrade runbook.", textW),
			hangingIndent("  2. ", "Tear down and reinstall: "+theme.Key.Render("[t]")+" deletes Substrate on this cluster now, with every actor, template, atespace, and WorkerPool (the cluster and the snapshot bucket are kept), and the install continues here. Exiting instead prints the GCP cleanup commands, including one that keeps the cluster.", textW),
			"",
			para.Render("Re-running the install track against an installed cluster is unsupported and leaves a mixed-version cluster, out of the upgrade order: the control plane and atelet roll to the new commit at once, while worker pools stay on the older worker image."),
		}, "\n")))
	case "teardown-confirm":
		sel := s.clusters[s.cursor]
		// Wrapped by the panel; the keys are left to the bottom bar, as on
		// the guard.
		panelW := min(w-4, 76)
		textW := panelW - 2
		para := lipgloss.NewStyle().Width(textW)
		// The prompt and its input come right after the title: the panel is
		// clamped from the bottom, and at 80×24 they were the part cut off,
		// so the name was typed blind and [enter] did nothing until it
		// matched, with no reason shown. What goes last is what the guard
		// has already said: what is kept.
		b.WriteString("\n" + theme.ErrorPanel.Width(panelW).Render(strings.Join([]string{
			theme.Warning.Render(fmt.Sprintf("Tear down Substrate on %q?", sel.Name)),
			"",
			"Type " + theme.Key.Render(sel.Name) + " to confirm:",
			s.confirmInput.View(),
			"",
			para.Render("Runs `ate-setup delete ate-system` against the cluster. It deletes:"),
			hangingIndent("  • ", "every actor, whether running, suspended, or crashed", textW),
			hangingIndent("  • ", "every ActorTemplate, atespace, and WorkerPool", textW),
			hangingIndent("  • ", "the control plane, the ate.dev CRDs, and the database volume", textW),
			"",
			para.Render("The cluster, its nodes, and the snapshot bucket are kept. The snapshots in the bucket then belong to no actor. The install then continues here."),
		}, "\n")))
	case "teardown":
		sel := s.clusters[s.cursor]
		b.WriteString("\n" + theme.Subtle.Render(fmt.Sprintf("Tearing down Substrate on %s…", sel.Name)) + "\n\n")
		b.WriteString(s.comp.view(w))
	case "partial":
		sel := s.clusters[s.cursor]
		panelW := min(w-4, 76)
		para := lipgloss.NewStyle().Width(panelW - 2)
		b.WriteString("\n" + theme.ErrorPanel.Width(panelW).Render(
			para.Render(theme.Warning.Render(fmt.Sprintf("Cluster %q has an ate-system namespace but no atelet.", sel.Name)))+"\n\n"+
				para.Render("That looks like an interrupted install or an unfinished delete, not a running Substrate. Re-running the install over it is safe: upstream's deploy steps are idempotent.")))
	case "confirm":
		sel := s.clusters[s.cursor]
		// Two outcomes, and the control plane picks which. GKE upgrades node
		// pools only up to the control plane's version, so a control plane
		// below the floor has to move first.
		//
		// Written as paragraphs for the panel to wrap, with no token longer
		// than the narrowest panel (about 40 columns at 80×24, beside the
		// sidebar): hard-wrapped lines broke mid-word there, and the panel was
		// taller than the window. The keys are not repeated here; the bottom
		// bar always shows them, outside the clamp.
		floor := gcp.MinSupportedRelease.String()
		panelW := min(w-4, 78)
		title := sel.Name + " is below " + floor + ", the oldest release Substrate supports."
		var paras []string
		if !sel.SupportedRelease() {
			paras = []string{
				"Its control plane runs " + sel.MasterVersion + ".",
				"Upgrade its control plane, then any node pool below " + floor + ", to " + floor + " or newer and come back.",
			}
		} else {
			pools := sel.PoolsBelowFloor()
			phrase := "1 node pool runs"
			if len(pools) > 1 {
				phrase = fmt.Sprintf("%d node pools run", len(pools))
			}
			// The names are wrapped here, between names, to the panel's text
			// width (its width less the padding): wrapped by the panel they
			// broke at the hyphens inside them.
			paras = []string{
				phrase + " below " + floor + ":\n" + strings.Join(poolNameLines(pools, panelW-2, maxPoolNameLines), "\n"),
				"Upgrade them to " + floor + " or newer and come back.",
			}
		}
		paras = append(paras, "Or [esc] and create a new cluster, made at "+s.deps.Setup.ClusterVersion+".")
		// No spacer line above it: at 80×24 that line is the panel's bottom
		// border.
		b.WriteString(theme.ErrorPanel.Width(panelW).Render(
			theme.Warning.Render(title) + "\n\n" + strings.Join(paras, "\n\n")))
	default:
		// Wrapped to the content width rather than broken by hand: at 80
		// columns the hand-broken lines ran past the edge and were cut.
		b.WriteString("\n" + theme.Subtle.Width(max(w-2, 20)).Render(
			"Substrate needs "+gcp.MinSupportedRelease.String()+" or newer on the control plane and every node pool. "+
				"New clusters are created at "+s.deps.Setup.ClusterVersion+"."))
	}
	return b.String()
}
