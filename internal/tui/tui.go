// Package tui is tc's Bubble Tea interface (docs/TUI.md).
//
// The model reads everything from the client's local cache when an Update
// arrives and View only formats what is already loaded. Anything that may
// touch the network runs in a tea.Cmd. Purely local writes (Send into the
// outbox, MarkRead, RetryFailed, DiscardFailed) run inline in Update so that
// two quick sends keep their order.
package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/skailama/tc/internal/agent"
	"github.com/skailama/tc/internal/agent/home"
	"github.com/skailama/tc/internal/agent/runner"
	"github.com/skailama/tc/internal/alert"
	"github.com/skailama/tc/internal/background"
	"github.com/skailama/tc/internal/client"
	"github.com/skailama/tc/internal/e2ecrypto"
	"github.com/skailama/tc/internal/notify"
	"github.com/skailama/tc/internal/proto"
	"github.com/skailama/tc/internal/release"
)

// Backend is the subset of *client.Client the UI uses. Tests fake it.
type Backend interface {
	Updates() <-chan client.Update
	Status() client.Status
	Me() proto.User

	Channels() []client.ChannelView
	Messages(ch uint64, limit int) []client.Message
	Thread(root uint64) []client.Message
	Users() []proto.User
	TypingUsers(ch uint64) []uint64
	Presence(user uint64) client.Presence

	Send(ch uint64, body string, thread uint64) error
	// Files (PROTOCOL.md §16; client/files.go).
	SendFiles(ch, thread uint64, caption string, paths ...string) (int64, error)
	Download(ctx context.Context, msg uint64, i int, dir string, progress func(done, total int64)) (string, error)
	MaxUpload() int64
	RetryFailed(local int64) error
	DiscardFailed(local int64) error
	MarkRead(ch, seq uint64) error
	Drafts() []client.Draft
	Draft(ch, thread uint64) string
	SetDraft(ch, thread uint64, body string) error
	Highlights() []string
	AddHighlight(word string) (bool, error)
	RemoveHighlight(word string) (bool, error)
	Activity(limit int) []client.ActivityItem
	ActivitySeen() int64
	SetActivitySeen(ms int64) error

	Edit(ctx context.Context, msg uint64, body string) error
	Delete(ctx context.Context, msg uint64) error
	React(ctx context.Context, msg uint64, emoji string) error
	Unreact(ctx context.Context, msg uint64, emoji string) error
	CreateChannel(ctx context.Context, name string, private bool, topic string) (proto.Channel, error)
	CreateEncryptedChannel(ctx context.Context, name, topic string) (proto.Channel, error)
	Join(ctx context.Context, ch uint64) error
	Leave(ctx context.Context, ch uint64) error
	AddMember(ctx context.Context, ch, user uint64) error
	RemoveMember(ctx context.Context, ch, user uint64) error
	EncryptChannel(ctx context.Context, ch uint64) error
	SetTopic(ctx context.Context, ch uint64, topic string) error
	OpenDM(ctx context.Context, users []uint64) (proto.Channel, error)
	History(ctx context.Context, ch, before uint64) (bool, error)
	SearchWith(ctx context.Context, a proto.SearchArgs) ([]proto.Message, error)
	CreateInvite(ctx context.Context, user uint64) (string, error)
	CreateTeamInvite(ctx context.Context, uses int, ttl time.Duration) (proto.InviteRes, error)
	DisableUser(ctx context.Context, user uint64) error
	SendTyping(ch uint64) error
	SetAway(away bool, status string) error
	SetDisplay(ctx context.Context, display string) error
	ThreadHistory(ctx context.Context, ch, root, before uint64) (bool, error)
	Pin(ctx context.Context, msg uint64) error
	Unpin(ctx context.Context, msg uint64) error
	Pins(ch uint64) []client.Message
	FetchPins(ctx context.Context, ch uint64) error
	Groups() []proto.Group
	SetGroup(ctx context.Context, name string, members []uint64) error
	Remind(ctx context.Context, at time.Time, text string, ch uint64) (uint64, error)
	Reminders(ctx context.Context) ([]proto.Reminder, error)
	DeleteReminder(ctx context.Context, id uint64) error
	// E2EStatus is an encrypted channel's key state (Off for others).
	E2EStatus(ch uint64) client.E2EStatus
	// Trust UX (local; VerifyGitHub fetches from GitHub).
	UnverifiedUsers() []uint64
	SafetyNumber(user uint64) (client.SafetyNumber, error)
	MarkVerified(user uint64, digits string) error
	VerifyGitHub(ctx context.Context, user uint64, login string) (client.GitHubCheck, error)
	KeyChangedMembers(ch uint64) []uint64
	PendingKeys(user uint64) []string
	AcceptKeyChanges(user uint64, fps []string, only bool) error
	ConfirmGitHub(res client.GitHubCheck) error
	Alarm(ch uint64) (client.AlarmInfo, bool)
	ClearAlarm(ch uint64) error
	// ChainRecoveryPlan previews, and RecoverChain does, accepting the
	// server's older key chain after a restore (online).
	ChainRecoveryPlan(ctx context.Context, ch uint64) (client.ChainRecovery, error)
	RecoverChain(ctx context.Context, plan client.ChainRecovery) error
	// Devices (devices.go): local list, refresh and revoke.
	Devices(user uint64) []client.DeviceInfo
	FindDevice(user uint64, prefix string) (client.DeviceInfo, error)
	RefreshDevices(ctx context.Context, user uint64) error
	RevokeDevice(ctx context.Context, dev e2ecrypto.DevID, allowSelf bool) (int, error)
	DeviceError() error // why this device isn't registered for encryption (nil: it is)
	// Agents (agent.go, agentpanel.go): the cached list and live statuses,
	// my agent's DM and access list, setup.
	Agents() []proto.Agent
	AgentStatus(ch, thread uint64) []client.AgentLive
	AgentThreads(ch uint64) []uint64
	AgentDM() (client.ChannelView, bool)
	OpenAgentDM(ctx context.Context) (proto.Channel, error)
	RegisterAgent(ctx context.Context, handle, icon string) (proto.Agent, error)
	UpdateAgent(ctx context.Context, handle, icon string) (proto.Agent, error)
	AgentAccess(ctx context.Context) ([]uint64, error)
	SetAgentAccess(ctx context.Context, add, remove []uint64) ([]uint64, error)
}

var (
	_ Backend      = (*client.Client)(nil)
	_ WatchBackend = (*client.Client)(nil)
)

// Run shows the UI until the user quits or ctx is cancelled. The caller
// runs c.Run(ctx) separately; the UI works from the cache while offline.
// version is this build's release tag, for the update notice.
func Run(ctx context.Context, c *client.Client, version string) error {
	return RunWatch(ctx, c, version, "")
}

// RunWatch is Run that watches @watch's shared pane once they stream one in
// a huddle we can join (tc watch @user); "" is plain Run.
func RunWatch(ctx context.Context, c *client.Client, version, watch string) error {
	env := notify.OSEnv()
	o := Options{Out: os.Stdout, Notifier: notify.New(env, os.Stdout), AwayAfter: awayAfter(os.Getenv("TC_AWAY_MIN")), Version: version, ExtCopy: defaultExtCopy,
		Tmux: os.Getenv("TMUX") != "", SSH: os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != "",
		NotifyEnv: alert.OSEnv(), PCKeys: keyNamesFor(os.Getenv("TC_KEYS"), runtime.GOOS).pc}
	o.Background = func() (bool, bool) {
		m, err := background.Local(c.Home())
		if err != nil {
			return false, false // can't tell (or can't install here): say nothing
		}
		return m.Installed(), true
	}
	o.UIPrefs = filepath.Join(c.Home(), "ui.json")
	o.Font = osFont
	o.Touches = underlineStyles(os.Getenv)
	o.FontFallback = symbolsFallback(os.Getenv)
	o.Hyperlinks = hyperlinks(os.Getenv)
	o.OpenURL = defaultOpenURL
	o.OpenFile = defaultOpenFile
	o.NoBrowser = runtime.GOOS != "darwin" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
	o.UpdateCheck = func() string {
		return release.Check(ctx, c.Home(), version, release.NewSource(), time.Now())
	}
	o.AgentDir = home.Dir(c.Home())
	o.AgentSetup = func(ctx context.Context, handle, icon string) error {
		if err := setupAgentHome(ctx, c.Home(), c.Config().Addr, handle, icon); err != nil {
			return fmt.Errorf("setting up its home failed: %w · run tc agent setup", err)
		}
		return startAgentHost(ctx, c.Home())
	}
	if h := notify.DetectHerdr(env); h != nil {
		o.Herdr = h
	}
	m := New(ctx, c, o)
	defer m.Close()
	if watch != "" {
		m.SetWatchTarget(watch)
	}
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion(), tea.WithReportFocus(),
		tea.WithContext(ctx), tea.WithOutput(os.Stdout))
	_, err := p.Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

// Options configures a Model.
type Options struct {
	// Out receives the bell and OSC 52 clipboard sequences. It should be the
	// terminal the program draws on. Both are single short writes made
	// between renderer frames; neither moves the cursor, so they don't
	// disturb the alt screen.
	Out io.Writer
	// ExtCopy copies to the system clipboard with a tool like pbcopy; nil:
	// OSC 52 only. It is the fallback for terminals and tmux setups that
	// drop OSC 52.
	ExtCopy func(context.Context, string) error
	// Tmux wraps OSC 52 for tmux passthrough; SSH skips ExtCopy (it would
	// reach the remote clipboard). Both are set from the environment in Run.
	Tmux, SSH bool
	// PCKeys spells key hints as words (Alt+K, Enter) instead of the Mac
	// symbols (⌥K, ⏎). Run sets it from TC_KEYS and the OS.
	PCKeys bool
	// Notifier gets mentions and DMs the user isn't looking at; nil: none.
	Notifier Notifier
	// NotifyEnv overrides stored notification settings (from the env).
	NotifyEnv NotifyEnv
	// Background reports whether tc background (notifications while tc is
	// closed) is on; /notify mentions it unless known is false. nil: never.
	Background func() (on, known bool)
	// Herdr is set when running inside herdr: unread badge, /share-pane.
	Herdr Herdr
	// AwayAfter sets presence to away after this long without a key; 0: never.
	AwayAfter time.Duration

	// Version is this build's version; a release tag pins the install.sh
	// URL in /invite's one-liner (proto.InstallScriptURL).
	Version string

	// UpdateCheck returns a newer release tag or "". It runs once, in the
	// background, after startup; nil: no check.
	UpdateCheck func() string

	// SnippetDir is the base for relative /snippet paths; "": the working directory.
	SnippetDir string

	// UIPrefs is the look-and-feel file (theme, density, sidebar,
	// animations); "": kept in memory only.
	UIPrefs string

	// Font checks for and installs the tc Symbols icon font; zero: never
	// installed (tests).
	Font FontHooks
	// Touches: the terminal draws curly and dotted underlines in a color
	// (SGR 4:3, 4:4, 58), detected conservatively in Run.
	Touches bool
	// FontFallback: the terminal draws tc Symbols from the installed font
	// (symbolsFallback), so Auto may pick that pack.
	FontFallback bool
	// Hyperlinks: URLs in messages go out as OSC 8 links (hyperlinks()).
	Hyperlinks bool
	// OpenURL opens an http(s) link in the browser; nil (tests) or over
	// SSH: l and /links copy the link instead.
	OpenURL func(context.Context, string) error
	// NoBrowser: a Linux session with no display, where xdg-open would
	// start and fail later; links are copied instead.
	NoBrowser bool
	// OpenFile opens a saved file with the desktop opener (o on a file);
	// nil (tests) or over SSH: o only saves.
	OpenFile func(context.Context, string) error
	// DownloadDir is where s and o save files; "": client.DownloadsDir().
	DownloadDir string

	// AgentDir is my agent's home (internal/agent/home) on this machine;
	// "": tc doesn't know of one (tests).
	AgentDir string
	// AgentSetup sets up a just-registered agent's home here: files,
	// config, its device login. nil: the panel only registers it.
	AgentSetup func(ctx context.Context, handle, icon string) error

	styles *styles // nil: from Out and NO_COLOR
	motion bool    // tests: run animations (off when styles is set)
}

// awayAfter parses TC_AWAY_MIN (minutes, default 15, 0 disables).
func awayAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 15 * time.Minute
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n * float64(time.Minute))
}

// startAgentHost turns on tc background, which runs the agent, and checks
// that the Claude Code it runs on can be found.
func startAgentHost(ctx context.Context, tcHome string) error {
	if err := runner.EnsurePath(ctx); err != nil {
		return err
	}
	m, err := background.Local(tcHome)
	if err == nil {
		err = background.TurnOn(ctx, m, tcHome)
	}
	if err != nil {
		return fmt.Errorf("tc background, which runs it, didn't start: %w · run tc background on", err)
	}
	return nil
}

// setupAgentHome makes a registered agent's home on this computer, as `tc
// agent setup` does: the files tc owns (the tc server's host on the
// sandbox's network list), config.json with its handle, icon and this
// machine's id, and its own device login with the owner's SSH key.
// tc background then runs it.
func setupAgentHome(ctx context.Context, tcHome, serverAddr, handle, icon string) error {
	dir := home.Dir(tcHome)
	var hosts []string
	if h, _, err := net.SplitHostPort(serverAddr); err == nil && h != "" {
		hosts = []string{h}
	}
	if err := home.EnsureWith(dir, home.Options{ExtraDomains: hosts}); err != nil {
		return err
	}
	cfg, err := home.LoadConfig(dir)
	if err != nil {
		return err
	}
	mid, err := agent.MachineID(tcHome)
	if err != nil {
		return err
	}
	cfg.Handle, cfg.Icon, cfg.HomeMachine = handle, icon, mid
	if err := home.SaveConfig(dir, cfg); err != nil {
		return err
	}
	dev := home.PathsFor(dir).DeviceHome
	var have client.Config
	if b, err := os.ReadFile(filepath.Join(dev, "config.json")); err == nil && json.Unmarshal(b, &have) == nil && have.Agent == handle {
		return nil // already signed in here: keep its device and keys
	}
	_, err = client.LoginAgent(ctx, tcHome, dev, handle)
	return err
}
