package aggregator

import (
	"html/template"
	"io"
	"time"

	"update-detector/internal/checker"
	"update-detector/internal/version"
)

var adminTemplate = template.Must(template.New("admin").Parse(adminTemplateSrc))

// agentView is the template-friendly projection of an AgentRecord — plain
// strings/bools instead of time.Time/pointers, so the template stays free
// of custom functions.
type agentView struct {
	ID                 string
	ShortID            string
	Hostname           string
	// RemoteAddr is the peer IP this host last contacted us from (LAN,
	// tailnet, ...) -- "" until it first checks in after upgrading to a
	// version that records it.
	RemoteAddr         string
	FirstSeen          string
	LastSeen           string
	HasReport          bool
	OK                 bool
	Errors             []string
	UpgradableTotal    int
	UpgradableSecurity int
	Upgrades           []checker.PackageUpgrade
	RebootRequired     bool
	OSUpdateAvailable  bool
	AgentVersion       string
	Platform           string
	CVESupported       bool
	CVEEnabled         bool
	CVECritical       int
	CVEHigh           int
	CVEMedium         int
	CVELow            int
	CVETotal          int
	CVEScanner        string
	CVEItems          []checker.Vulnerability

	// AnyStreamConnected, CompanionConnected, CompanionVersion, and
	// RecentResults are only meaningful once Approved -- nothing has
	// anything to connect to, or report on, before that.
	//
	// AnyStreamConnected is true whether the connected stream is the
	// companion or the agent itself (see ClientKind) -- shown in the
	// Agent column, gating Force-recheck's display, since recheck works
	// over either kind of stream (a connected companion also relays it
	// to the agent locally -- see execute.go's own triggerRecheck).
	// CompanionConnected is strictly kind==companion -- shown in the
	// separate Companion column, gating apply-only controls, since only
	// a real companion can run apt-get/winget. These used to render
	// together in one column with a "(via agent)" qualifier on
	// "connected" to disambiguate which kind was live; kept apart now so
	// the Agent column's own connectivity is never displayed as if it
	// were the companion's.
	AnyStreamConnected bool
	CompanionConnected bool
	CompanionVersion   string
	RecentResults      []resultView

	// AggregatorPresent is whether this row's own companion last reported
	// detecting the aggregator itself running (natively or as a Docker
	// container) on the same host -- gates the "Update aggregator" button
	// so it doesn't show up on every host with a connected companion,
	// only ones where clicking it wouldn't just fail immediately (see
	// SelfUpdate's DeployNone fallthrough).
	AggregatorPresent bool

	// AgentPresent is whether this row's own companion last reported
	// detecting agent running (natively or as a Docker container)
	// on this same host.
	AgentPresent bool

	// AgentUpdateAvailable/CompanionUpdateAvailable compare this row's own
	// reported agent/companion version against adminPageData.LatestVersion
	// -- false whenever LatestVersion is empty (no successful self-update
	// check has completed yet), the reported version doesn't parse, or
	// the aggregator itself is behind (see toAgentView's aggregatorBehind
	// -- the server would reject that request anyway).
	AgentUpdateAvailable     bool
	CompanionUpdateAvailable bool

	// PendingActionID is the action currently in flight for this agent,
	// if any (mirrors CompanionHub's own pending map) -- lets a page
	// load/reload auto-resume watching its live output, not just the tab
	// that originally triggered it.
	PendingActionID string

	// NotifyMode is this host's offline-alert state for the segmented
	// control: "on", "snooze", or "off" (see AgentRecord.NotifyMode).
	NotifyMode string
	// MutedUntil is a temporary mute's expiry as RFC3339, or "" when
	// none is active — renders the "Snoozed until …" status.
	MutedUntil string
	// NotifyUpdates/NotifyResults are the host's per-kind notification
	// toggles beside the offline segmented control.
	NotifyUpdates bool
	NotifyResults bool
}

type resultView struct {
	Success     bool
	Message     string
	CompletedAt string
}

type adminPageData struct {
	AggregatorVersion string
	// LatestVersion is the latest release internal/selfupdate has found,
	// or "" if no successful check has completed yet.
	LatestVersion             string
	AggregatorUpdateAvailable bool
	// SelfUpdateConfigured is false when the aggregator was built without
	// a selfupdate.Client at all -- hides the channel toggle entirely
	// rather than showing a control that would just 501 on every use.
	SelfUpdateConfigured bool
	// SelfUpdateChannel mirrors selfupdate.Client's own current channel
	// (SELF_UPDATE_CHANNEL at startup, or whatever an operator has since
	// switched it to via the selector below) -- one of version.Channels.
	SelfUpdateChannel string
	// AlertState/AlertDetail render the page-level offline-alerts strip
	// in plain words (see Server.alertSummary): e.g. "On" / "via
	// telegram · after 5m down". Preformatted server-side so the
	// template stays free of custom functions.
	AlertState  string
	AlertDetail string
	// AlertsLive dims per-host notify blocks when fleet-wide alerts
	// can't fire at all; AlertEnabled/AlertAfter drive the global
	// control row's switch position and grace select.
	AlertsLive   bool
	AlertEnabled bool
	AlertAfter   string
	// AdminUser is the Tailscale identity (email) the /admin gate
	// resolved, or "" when ADMIN_AUTH=none -- shown in the header so an
	// operator can tell which tailnet user they're acting as.
	AdminUser                   string
	Pending                     []agentView
	Approved                    []agentView
	Rejected                    []agentView
}

// updateAvailable reports whether latest (adminPageData.LatestVersion,
// possibly "") is a newer release than current (a specific host's own
// reported agent/companion version, possibly "" if never reported) --
// false, not an error, for anything unset or unparseable, since this
// only ever gates a UI affordance, never a trust decision (that
// enforcement lives server-side in handleAdminSelfUpdate itself).
func updateAvailable(latest, current string) bool {
	if latest == "" || current == "" {
		return false
	}
	cmp, err := version.Compare(latest, current)
	return err == nil && cmp > 0
}

// outOfChannel reports whether current is a version that does not meet the
// channel's minimum stability (e.g. a pre-release installed on the release
// channel), so the host should be offered the channel's latest even when
// that latest is older by version number. Used to allow moving off a
// pre-release track onto a more restrictive one.
func outOfChannel(current, channel string) bool {
	if current == "" || channel == "" {
		return false
	}
	ok, err := version.MeetsChannel(current, channel)
	if err != nil {
		return false
	}
	return !ok
}

func toAgentView(rec AgentRecord, hub *CompanionHub, latestVersion, channel string) agentView {
	kind, connected := hub.Kind(rec.ID)
	companionVersion := hub.CompanionVersion(rec.ID)
	// aggregatorBehind mirrors handleAdminSelfUpdate's own dependency-
	// ordering rule (component != "aggregator" is rejected, 409, when
	// TargetVersion is newer than the aggregator's own running version):
	// while the aggregator itself is behind, any agent/companion update
	// button would just target a version the server will refuse, so
	// don't offer it at all -- "Update aggregator" is the only real
	// option until that's no longer true.
	aggregatorBehind := updateAvailable(latestVersion, version.Version)
	now := time.Now()
	v := agentView{
		ID:                       rec.ID,
		ShortID:                  shortID(rec.ID),
		Hostname:                 rec.Hostname,
		CVEEnabled:               rec.CVEEnabled,
		RemoteAddr:               rec.LastRemoteAddr,
		NotifyMode:               rec.NotifyMode(now),
		NotifyUpdates:            rec.NotifyUpdates,
		NotifyResults:            rec.NotifyResults,
		AnyStreamConnected:       connected,
		CompanionConnected:       connected && kind == KindCompanion,
		CompanionVersion:         companionVersion,
		CompanionUpdateAvailable: (updateAvailable(latestVersion, companionVersion) || outOfChannel(companionVersion, channel)) && !aggregatorBehind,
		AggregatorPresent:        hub.AggregatorPresent(rec.ID),
		AgentPresent:             hub.AgentPresent(rec.ID),
	}
	if actionID, ok := hub.Pending(rec.ID); ok {
		v.PendingActionID = actionID
	}
	if rec.MutedUntil != nil && now.Before(*rec.MutedUntil) {
		v.MutedUntil = rec.MutedUntil.Format(time.RFC3339)
	}
	if !rec.FirstSeen.IsZero() {
		v.FirstSeen = rec.FirstSeen.Format(time.RFC3339)
	}
	if !rec.LastSeen.IsZero() {
		v.LastSeen = rec.LastSeen.Format(time.RFC3339)
	}
	if rec.LastReport != nil {
		v.HasReport = true
		v.OK = rec.LastReport.OK
		v.Errors = rec.LastReport.Errors
		v.UpgradableTotal = rec.LastReport.Packages.UpgradableTotal
		v.UpgradableSecurity = rec.LastReport.Packages.UpgradableSecurity
		v.Upgrades = rec.LastReport.Packages.Upgrades
		v.RebootRequired = rec.LastReport.RebootRequired
		v.OSUpdateAvailable = rec.LastReport.OS.UpdateAvailable
		v.AgentVersion = rec.LastReport.AgentVersion
		v.Platform = rec.LastReport.Platform
		v.CVESupported = cveSupportedPlatform(v.Platform)
		v.CVEEnabled = rec.CVEEnabled
		v.CVECritical = rec.LastReport.Vulnerabilities.Critical
		v.CVEHigh = rec.LastReport.Vulnerabilities.High
		v.CVEMedium = rec.LastReport.Vulnerabilities.Medium
		v.CVELow = rec.LastReport.Vulnerabilities.Low
		v.CVETotal = rec.LastReport.Vulnerabilities.Total
		v.CVEScanner = rec.LastReport.Vulnerabilities.Scanner
		v.CVEItems = rec.LastReport.Vulnerabilities.Items
		v.AgentUpdateAvailable = (updateAvailable(latestVersion, v.AgentVersion) || outOfChannel(v.AgentVersion, channel)) && !aggregatorBehind
	}
	// Results() is oldest-first; show most recent first.
	results := hub.Results(rec.ID)
	for i := len(results) - 1; i >= 0; i-- {
		r := results[i]
		v.RecentResults = append(v.RecentResults, resultView{
			Success:     r.Success,
			Message:     r.Message,
			CompletedAt: r.CompletedAt.Format(time.RFC3339),
		})
	}
	return v
}

// cveSupportedPlatform reports whether CVE detection is actually implemented
// for the host's platform. Today that's only the Debian/Ubuntu checkers;
// Windows and macOS hosts must not be offered the toggle (or show CVE
// counts) until a detector exists for them.
func cveSupportedPlatform(platform string) bool {
	return platform == "ubuntu" || platform == "debian" || platform == "rhel"
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func renderAdminPage(w io.Writer, data adminPageData) error {
	return adminTemplate.Execute(w, data)
}

const adminTemplateSrc = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Update Detector</title>
  <style>
    :root {
      --bg: #f8f9fa; --surface: #fff; --surface-hover: #f1f3f5;
      --border: #e9ecef; --border-strong: #dee2e6;
      --text: #212529; --text-secondary: #868e96; --text-muted: #adb5bd;
      --green: #40c057; --green-bg: #d3f9d8; --green-text: #2b8a3e;
      --red: #fa5252; --red-bg: #ffe3e3; --red-text: #c92a2a;
      --orange: #fd7e14; --orange-bg: #fff4e6; --orange-text: #d9480f;
      --blue: #4c6ef5; --blue-bg: #dbe4ff; --blue-text: #364fc7;
      --radius: 10px; --radius-sm: 6px;
      --shadow: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
      --shadow-md: 0 4px 12px rgba(0,0,0,.08);
      --transition: .15s ease;
    }
    @media(prefers-color-scheme:dark) {
      :root {
        --bg: #1a1b1e; --surface: #25262b; --surface-hover: #2c2e33;
        --border: #373840; --border-strong: #47484e;
        --text: #e4e5e7; --text-secondary: #909296; --text-muted: #5c5e66;
        --green: #51cf66; --green-bg: #1b3a21; --green-text: #69db7c;
        --red: #ff6b6b; --red-bg: #3a1b1b; --red-text: #ffa8a8;
        --orange: #ffa94d; --orange-bg: #3a2b1b; --orange-text: #ffd8a8;
        --blue: #748ffc; --blue-bg: #1b243a; --blue-text: #91a7ff;
        --shadow: 0 1px 3px rgba(0,0,0,.3); --shadow-md: 0 4px 12px rgba(0,0,0,.4);
      }
    }
    *, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
      background: var(--bg); color: var(--text); line-height: 1.5;
      min-height: 100dvh; -webkit-font-smoothing: antialiased;
    }
    a { color: var(--blue); text-decoration: none; } a:hover { text-decoration: underline; }
    button {
      cursor: pointer; border: 1px solid var(--border-strong); border-radius: var(--radius-sm);
      padding: .35rem .75rem; font-size: .813rem; font-weight: 500;
      background: var(--surface); color: var(--text); transition: var(--transition);
      display: inline-flex; align-items: center; gap: .3rem; white-space: nowrap;
    }
    button:hover { background: var(--surface-hover); }
    button:active { transform: scale(.97); }
    form { display: inline; }
    .btn-primary { background: var(--blue); color: #fff; border-color: var(--blue); }
    .btn-primary:hover { filter: brightness(1.1); background: var(--blue); }
    .btn-danger { background: var(--red); color: #fff; border-color: var(--red); }
    .btn-danger:hover { filter: brightness(1.1); background: var(--red); }
    .btn-success { background: var(--green); color: #fff; border-color: var(--green); }
    .btn-success:hover { filter: brightness(1.1); background: var(--green); }
    .btn-warn { background: var(--orange); color: #fff; border-color: var(--orange); }
    .btn-warn:hover { filter: brightness(1.1); background: var(--orange); }
    .btn-sm { padding: .2rem .5rem; font-size: .75rem; }

    /* Layout */
    .container { max-width: 960px; margin: 0 auto; padding: 1rem; }
    @media(min-width:640px) { .container { padding: 1.5rem; } }

    /* Header */
    .header {
      display: flex; align-items: center; justify-content: space-between;
      flex-wrap: wrap; gap: .5rem; margin-bottom: 1rem;
    }
    .header h1 { font-size: 1.25rem; font-weight: 700; display: flex; align-items: center; gap: .5rem; }
    .header h1 svg { width: 24px; height: 24px; }
    .version-badge {
      font-size: .7rem; font-weight: 600; background: var(--blue-bg); color: var(--blue-text);
      padding: .15rem .45rem; border-radius: 99px; letter-spacing: .02em;
    }

    /* Banners */
    .banner {
      padding: .75rem 1rem; border-radius: var(--radius); margin-bottom: .75rem;
      font-size: .875rem; display: flex; align-items: flex-start; gap: .5rem;
    }
    .banner-warn { background: var(--orange-bg); color: var(--orange-text); }
    .banner-info { background: var(--blue-bg); color: var(--blue-text); }
    .restart-banner {
      display: none; position: sticky; top: 0; z-index: 100;
      background: var(--green); color: #fff; padding: .75rem 1rem;
      border-radius: var(--radius); margin-bottom: .75rem;
      font-size: .875rem; font-weight: 500;
    }

    /* Channel toggle */
    .channel-row {
      display: flex; align-items: center; gap: .75rem; flex-wrap: wrap;
      font-size: .813rem; color: var(--text-secondary); margin-bottom: .75rem;
    }
    .channel-row label {
      display: inline-flex; align-items: center; gap: .25rem; cursor: pointer;
      padding: .2rem .5rem; border-radius: var(--radius-sm); transition: var(--transition);
    }
    .channel-row label:hover { background: var(--surface-hover); }
    .channel-row input[type=radio] { accent-color: var(--blue); }

    /* Offline-alerts strip + per-host notify block */
    .alert-strip {
      display: flex; align-items: center; gap: .5rem; flex-wrap: wrap;
      font-size: .813rem; color: var(--text-secondary); margin-bottom: .75rem;
    }
    .alert-strip strong { color: var(--text); }
    .alert-strip label {
      display: inline-flex; align-items: center; gap: .25rem; cursor: pointer;
      padding: .2rem .5rem; border-radius: var(--radius-sm); transition: var(--transition);
    }
    .alert-strip label:hover { background: var(--surface-hover); }
    .alert-strip input[type=radio] { accent-color: var(--blue); margin: 0; }
    .alert-strip select {
      font-size: .75rem; padding: .2rem .35rem; border-radius: var(--radius-sm);
      border: 1px solid var(--border-strong); background: var(--surface); color: var(--text);
    }
    .notify-row {
      display: flex; align-items: center; gap: .5rem; flex-wrap: wrap;
      font-size: .813rem; color: var(--text-secondary);
      margin-top: .5rem; padding-top: .5rem; border-top: 1px solid var(--border);
    }
    .notify-title { font-weight: 600; }
    .notify-row label {
      display: inline-flex; align-items: center; gap: .25rem; cursor: pointer;
      padding: .2rem .5rem; border-radius: var(--radius-sm); transition: var(--transition);
    }
    .notify-row label:hover { background: var(--surface-hover); }
    .notify-row input[type=radio] { accent-color: var(--blue); margin: 0; }
    .notify-row input[type=checkbox] { accent-color: var(--blue); margin: 0; }
    .notify-kind { font-size: .75rem; color: var(--text-muted); }
    .notify-row select {
      font-size: .75rem; padding: .2rem .35rem; border-radius: var(--radius-sm);
      border: 1px solid var(--border-strong); background: var(--surface); color: var(--text);
    }
    .notify-status { font-size: .75rem; color: var(--text-muted); }
    .notify-paused { opacity: .55; }

    /* Links row */
    .links-row {
      display: flex; gap: .75rem; flex-wrap: wrap; font-size: .813rem;
      margin-bottom: 1rem; padding-bottom: .75rem; border-bottom: 1px solid var(--border);
    }

    /* Section */
    .section { margin-bottom: 1.5rem; }
    .section-head {
      display: flex; align-items: center; justify-content: space-between;
      margin-bottom: .5rem;
    }
    .section-title {
      font-size: .938rem; font-weight: 600; color: var(--text-secondary);
      text-transform: uppercase; letter-spacing: .04em;
    }
    .section-count {
      font-size: .75rem; font-weight: 700; background: var(--border);
      color: var(--text-secondary); padding: .1rem .5rem; border-radius: 99px;
    }

    /* Empty state */
    .empty {
      text-align: center; padding: 1.5rem; color: var(--text-muted);
      font-size: .875rem;
    }

    /* Host cards */
    .host-card {
      background: var(--surface); border: 1px solid var(--border);
      border-radius: var(--radius); padding: 1rem; margin-bottom: .5rem;
      box-shadow: var(--shadow); transition: var(--transition);
    }
    .host-card:hover { box-shadow: var(--shadow-md); }
    .host-offline {
      border-color: var(--red); border-left-width: 3px;
      opacity: .92;
    }
    .offline-banner {
      font-size: .75rem; color: var(--red-text); background: var(--red-bg);
      padding: .35rem .6rem; border-radius: var(--radius-sm); margin-bottom: .5rem;
      display: flex; align-items: center; gap: .35rem;
    }
    .host-top {
      display: flex; align-items: center; justify-content: space-between;
      flex-wrap: wrap; gap: .5rem; margin-bottom: .5rem;
    }
    .host-name {
      font-weight: 600; font-size: 1rem; display: flex; align-items: center; gap: .4rem;
    }
    .host-id { font-size: .7rem; color: var(--text-muted); font-family: monospace; }
    .host-badges { display: flex; gap: .35rem; flex-wrap: wrap; }

    /* Status badges */
    .badge {
      font-size: .688rem; font-weight: 600; padding: .15rem .5rem;
      border-radius: 99px; display: inline-flex; align-items: center; gap: .25rem;
      white-space: nowrap;
    }
    .badge-ok { background: var(--green-bg); color: var(--green-text); }
    .badge-bad { background: var(--red-bg); color: var(--red-text); }
    .badge-warn { background: var(--orange-bg); color: var(--orange-text); }
    .badge-info { background: var(--blue-bg); color: var(--blue-text); }
    .badge-muted { background: var(--border); color: var(--text-muted); }
    .badge::before {
      content: ''; width: 6px; height: 6px; border-radius: 50%;
      display: inline-block; flex-shrink: 0;
    }
    .badge-ok::before { background: var(--green); }
    .badge-bad::before { background: var(--red); }
    .badge-warn::before { background: var(--orange); }
    .badge-info::before { background: var(--blue); }
    .badge-muted::before { background: var(--text-muted); }

    /* Host details */
    .host-meta {
      display: flex; gap: 1rem; flex-wrap: wrap; font-size: .813rem;
      color: var(--text-secondary); margin-bottom: .5rem;
    }
    .host-meta span { display: inline-flex; align-items: center; gap: .25rem; }
    .host-report {
      font-size: .813rem; color: var(--text-secondary);
      display: flex; flex-wrap: wrap; gap: .5rem; align-items: baseline;
    }
    .host-report strong { color: var(--text); }

    /* Actions row */
    .host-actions {
      display: flex; flex-wrap: wrap; gap: .35rem; margin-top: .5rem;
      padding-top: .5rem; border-top: 1px solid var(--border);
    }

    /* Details/summary */
    details { margin-top: .25rem; }
    summary {
      cursor: pointer; font-size: .813rem; color: var(--blue);
      padding: .2rem 0; user-select: none;
    }
    summary:hover { text-decoration: underline; }
    details[open] summary { margin-bottom: .25rem; }
    .pkg-list {
      list-style: none; font-size: .813rem; display: flex; flex-direction: column; gap: .2rem;
    }
    .pkg-list li {
      padding: .2rem .5rem; border-radius: var(--radius-sm);
      display: flex; align-items: center; gap: .4rem;
    }
    .pkg-list li:hover { background: var(--surface-hover); }
    .pkg-sec { color: var(--red-text); font-weight: 600; }
    .pkg-arrow { color: var(--text-muted); }
    .pkg-ver { font-family: monospace; font-size: .75rem; color: var(--text-secondary); }

    /* Apply form */
    .apply-form { font-size: .813rem; }
    .apply-form label {
      display: flex; align-items: center; gap: .3rem; padding: .15rem 0; cursor: pointer;
    }
    .apply-form input[type=checkbox] { accent-color: var(--blue); }

    /* Output pane */
    .output-pane {
      display: none; background: #1e1e1e; color: #d4d4d4;
      font-family: 'SF Mono', 'Fira Code', 'Cascadia Code', monospace;
      font-size: .75rem; padding: .75rem; margin-top: .5rem;
      max-height: 240px; overflow-y: auto; white-space: pre-wrap;
      border-radius: var(--radius-sm); line-height: 1.6;
    }

    /* Recent results */
    .results-list { list-style: none; font-size: .813rem; }
    .results-list li {
      padding: .2rem 0; display: flex; gap: .5rem; align-items: baseline;
      color: var(--text-secondary);
    }
    .results-list .res-ok { color: var(--green-text); }
    .results-list .res-bad { color: var(--red-text); }

    /* Pending cards (simpler) */
    .pending-card {
      background: var(--surface); border: 1px solid var(--border);
      border-radius: var(--radius); padding: .75rem 1rem;
      margin-bottom: .5rem; box-shadow: var(--shadow);
      display: flex; align-items: center; justify-content: space-between;
      flex-wrap: wrap; gap: .5rem;
    }
    .pending-info { display: flex; align-items: center; gap: .75rem; flex-wrap: wrap; }
    .pending-info .host-name { font-size: .938rem; }
    .pending-actions { display: flex; gap: .35rem; }

    /* Rejected cards */
    .rejected-card {
      background: var(--surface); border: 1px solid var(--border);
      border-radius: var(--radius); padding: .75rem 1rem;
      margin-bottom: .5rem; box-shadow: var(--shadow);
      display: flex; align-items: center; justify-content: space-between;
      flex-wrap: wrap; gap: .5rem; opacity: .7;
    }

    /* Scrollbar */
    .output-pane::-webkit-scrollbar { width: 6px; }
    .output-pane::-webkit-scrollbar-track { background: transparent; }
    .output-pane::-webkit-scrollbar-thumb { background: #555; border-radius: 3px; }
  </style>
</head>
<body>
  <div class="container">
    <div id="restartBanner" class="restart-banner">Updating the aggregator&hellip; this page will reload automatically once it's back.</div>

    <div class="header">
      <h1>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 11-6.219-8.56"/><polyline points="21 3 21 9 15 9"/><path d="M12 8v4l3 3"/></svg>
        Update Detector
        <span class="version-badge">{{.AggregatorVersion}}</span>
        {{if .AdminUser}}<span class="version-badge" title="Tailscale identity">{{.AdminUser}}</span>{{end}}
      </h1>
    </div>

    <div class="alert-strip">🔔 Offline alerts:
      <label><input type="radio" name="alerts-global" value="on" {{if .AlertEnabled}}checked{{end}} onchange="postAlertSettings()"> On</label>
      <label><input type="radio" name="alerts-global" value="off" {{if not .AlertEnabled}}checked{{end}} onchange="postAlertSettings()"> Off</label>
      <span>after</span>
      <select id="alert-after" onchange="postAlertSettings()" title="How long a host must stay disconnected before alerting (1m–24h)">
        <option value="1m" {{if eq .AlertAfter "1m"}}selected{{end}}>1m</option>
        <option value="2m" {{if eq .AlertAfter "2m"}}selected{{end}}>2m</option>
        <option value="5m" {{if eq .AlertAfter "5m"}}selected{{end}}>5m</option>
        <option value="10m" {{if eq .AlertAfter "10m"}}selected{{end}}>10m</option>
        <option value="15m" {{if eq .AlertAfter "15m"}}selected{{end}}>15m</option>
        <option value="30m" {{if eq .AlertAfter "30m"}}selected{{end}}>30m</option>
        <option value="1h" {{if eq .AlertAfter "1h"}}selected{{end}}>1h</option>
      </select>
      <span class="notify-status">{{.AlertDetail}}</span>
    </div>

    {{if .SelfUpdateConfigured}}
    <div class="channel-row">
      Channel:
      <label><input type="radio" name="selfUpdateChannel" value="alpha" {{if eq .SelfUpdateChannel "alpha"}}checked{{end}} onchange="postSelfUpdateChannel('alpha')"> Alpha</label>
      <label><input type="radio" name="selfUpdateChannel" value="beta" {{if eq .SelfUpdateChannel "beta"}}checked{{end}} onchange="postSelfUpdateChannel('beta')"> Beta</label>
      <label><input type="radio" name="selfUpdateChannel" value="rc" {{if eq .SelfUpdateChannel "rc"}}checked{{end}} onchange="postSelfUpdateChannel('rc')"> RC</label>
      <label><input type="radio" name="selfUpdateChannel" value="release" {{if eq .SelfUpdateChannel "release"}}checked{{end}} onchange="postSelfUpdateChannel('release')"> Release</label>
    </div>
    {{end}}

    {{if .AggregatorUpdateAvailable}}
    <div class="banner banner-warn">
      <strong>{{.LatestVersion}}</strong> is available (running <strong>{{.AggregatorVersion}}</strong>).
      Use "Update aggregator" from the host that runs it.
    </div>
    {{end}}

    {{if .LatestVersion}}
    <div class="channel-row" style="margin-top:.5rem">
      Fleet update:
      <button class="btn-sm" onclick="updateAll('agent')" title="Trigger self-update for every approved host whose agent is behind {{.LatestVersion}}">Update all agents</button>
      <button class="btn-sm" onclick="updateAll('companion')" title="Trigger self-update for every approved host whose companion is behind {{.LatestVersion}}">Update all companions</button>
    </div>
    {{end}}

    <div class="links-row">
      <a href="/admin/notifications">🔔 Notifications</a>
      <a href="/admin/audit">🧾 Audit log</a>
      <a href="/widgets/packages">All packages</a>
      <a href="/widgets/packages?security=true">Security only</a>
      <a href="/widgets/summary">Summary</a>
    </div>

    {{if .Pending}}
    <div class="section">
      <div class="section-head">
        <span class="section-title">Pending</span>
        <span class="section-count">{{len .Pending}}</span>
      </div>
      {{range .Pending}}
      <div class="pending-card">
        <div class="pending-info">
          <span class="host-name">{{.Hostname}}</span>
          <span class="host-id">{{.ShortID}}</span>
          {{if .RemoteAddr}}<span class="host-id">{{.RemoteAddr}}</span>{{end}}
          <span class="badge badge-muted">{{.FirstSeen}}</span>
        </div>
        <div class="pending-actions">
          <form method="post" action="/admin/agents/{{.ID}}/approve"><button class="btn-success btn-sm">Approve</button></form>
          <form method="post" action="/admin/agents/{{.ID}}/reject"><button class="btn-danger btn-sm">Reject</button></form>
        </div>
      </div>
      {{end}}
    </div>
    {{end}}

    <div class="section">
      <div class="section-head">
        <span class="section-title">Hosts</span>
        <span class="section-count">{{len .Approved}}</span>
      </div>
      {{if .Approved}}
      {{range .Approved}}
      <div class="host-card{{if not .AnyStreamConnected}} host-offline{{end}}" data-host-id="{{.ID}}" data-hostname="{{.Hostname}}">
        {{if not .AnyStreamConnected}}<div class="offline-banner">⚠ Host offline — powered off? No agent or companion connected{{if .LastSeen}} (last seen {{.LastSeen}}){{end}}</div>{{end}}
        <div class="host-top">
          <div>
            <span class="host-name">{{.Hostname}}</span>
            <span class="host-id">{{.ShortID}}</span>
          </div>
          <div class="host-badges">
            {{if .HasReport}}
              {{if .OK}}<span class="badge badge-ok">OK</span>{{else}}<span class="badge badge-bad">Needs attention</span>{{end}}
              {{if .RebootRequired}}<span class="badge badge-warn">Reboot</span>{{end}}
              {{if .OSUpdateAvailable}}<span class="badge badge-warn">OS upgrade</span>{{end}}
            {{else}}
              <span class="badge badge-muted">No report</span>
            {{end}}
            {{if .AnyStreamConnected}}
              {{if .CompanionConnected}}
                <span class="badge badge-ok">Agent</span>
                <span class="badge badge-ok">Companion</span>
              {{else}}
                <span class="badge badge-ok">Agent</span>
                <span class="badge badge-bad">Companion offline</span>
              {{end}}
            {{else}}
              <span class="badge badge-bad">Agent offline</span>
              <span class="badge badge-bad">Companion offline</span>
              <span class="badge badge-bad">Host offline</span>
            {{end}}
            {{if eq .NotifyMode "off"}}<span class="badge badge-muted">🔕 alerts off</span>{{else if eq .NotifyMode "snooze"}}<span class="badge badge-warn">🔕 snoozed</span>{{end}}
          </div>
        </div>

        <div class="host-meta">
          {{if .AgentVersion}}<span>Agent {{.AgentVersion}}</span>{{end}}
          {{if .CompanionVersion}}<span>Companion {{.CompanionVersion}}{{if not .CompanionConnected}} (offline){{end}}</span>{{end}}
          {{if .RemoteAddr}}<span>{{.RemoteAddr}}</span>{{end}}
          {{if .LastSeen}}<span>Last seen {{.LastSeen}}</span>{{end}}
        </div>
        {{if .HasReport}}
        <div class="host-report">
          <span><strong>{{.UpgradableTotal}}</strong> upgradable</span>
          <span><strong>{{.UpgradableSecurity}}</strong> security</span>
          {{if and .CVESupported .CVEEnabled (gt .CVETotal 0)}}<span style="font-size:.75rem;opacity:.7">{{.CVECritical}} critical, {{.CVEHigh}} high, {{.CVEMedium}} medium, {{.CVELow}} low CVE{{if .CVEScanner}} ({{.CVEScanner}}){{end}}</span>{{end}}
          <a href="/widgets/hosts/{{.Hostname}}" style="font-size:.75rem">JSON</a>
        </div>

        {{if .Upgrades}}
        <details>
          <summary>{{len .Upgrades}} package{{if gt (len .Upgrades) 1}}s{{end}}</summary>
          <ul class="pkg-list">
            {{range .Upgrades}}
            <li>
              {{if .Security}}<span class="pkg-sec">{{.Name}}</span>{{else}}{{.Name}}{{end}}
              {{if .CurrentVersion}}<span class="pkg-ver">{{.CurrentVersion}}</span>{{end}}
              <span class="pkg-arrow">&rarr;</span>
              <span class="pkg-ver">{{.CandidateVersion}}</span>
            </li>
            {{end}}
          </ul>
        </details>
        {{end}}

        {{if and .CVESupported .CVEEnabled .CVEItems}}
        <details>
          <summary>{{len .CVEItems}} CVE{{if gt (len .CVEItems) 1}}s{{end}}{{if gt (len .CVEItems) 50}} (showing first 50){{end}}</summary>
          <ul class="pkg-list">
            {{range $i, $cve := .CVEItems}}{{if lt $i 50}}
            <li>
              {{if eq $cve.Severity "critical"}}<span class="pkg-sec">{{$cve.ID}}</span>
              {{else if eq $cve.Severity "high"}}<span style="color:var(--amber-text)">{{$cve.ID}}</span>
              {{else}}{{$cve.ID}}{{end}}
              <span class="pkg-ver">{{$cve.Severity}}</span>
              {{if $cve.Package}}<span>{{$cve.Package}}</span>{{end}}
            </li>
            {{end}}{{end}}
          </ul>
        </details>
        {{end}}

        {{if .Errors}}
        <div style="font-size:.75rem;color:var(--red-text);margin-top:.25rem">
          {{range .Errors}}{{.}}; {{end}}
        </div>
        {{end}}
        {{end}}

        <div class="notify-row{{if not $.AlertsLive}} notify-paused{{end}}">
          <span class="notify-title">🔔 Alerts</span>
          <span class="notify-kind">Offline</span>
          <label><input type="radio" name="notify-{{.ID}}" value="on" {{if eq .NotifyMode "on"}}checked{{end}} onchange="postNotifyMode('{{.ID}}')"> On</label>
          <label><input type="radio" name="notify-{{.ID}}" value="snooze" {{if eq .NotifyMode "snooze"}}checked{{end}} onchange="postNotifyMode('{{.ID}}')"> Snooze</label>
          <select id="mutedur-{{.ID}}" {{if ne .NotifyMode "snooze"}}hidden{{end}} onchange="postNotifyMode('{{.ID}}')" title="Snooze offline alerts for a while; they resume on their own">
            <option value="1h">1h</option>
            <option value="8h" selected>8h</option>
            <option value="24h">24h</option>
            <option value="72h">3d</option>
            <option value="168h">7d</option>
          </select>
          <label><input type="radio" name="notify-{{.ID}}" value="off" {{if eq .NotifyMode "off"}}checked{{end}} onchange="postNotifyMode('{{.ID}}')"> Off</label>
          <span class="notify-status">{{if eq .NotifyMode "snooze"}}Snoozed until {{.MutedUntil}}{{else if eq .NotifyMode "off"}}Off{{else}}On{{end}}</span>
          <label title="Update-available alerts for this host"><input type="checkbox" {{if .NotifyUpdates}}checked{{end}} onchange="postNotifyPref('{{.ID}}', 'notify-updates', this.checked)"> Updates</label>
          <label title="Apply/self-update outcome messages for this host"><input type="checkbox" {{if .NotifyResults}}checked{{end}} onchange="postNotifyPref('{{.ID}}', 'notify-results', this.checked)"> Results</label>
        </div>

        <div class="host-actions">
          <label class="verbose-toggle" style="font-size:.75rem;font-weight:normal" title="Stream the real apt-get/apt-check/winget output instead of a short progress summary">
            <input type="checkbox" id="verbose-{{.ID}}"> verbose
          </label>
          <button class="btn-sm" onclick="forceRecheck('{{.ID}}')" title="Re-scan now">Force recheck</button>
          {{if .CVESupported}}<label class="verbose-toggle" style="font-size:.75rem;font-weight:normal" title="Enable CVE/vulnerability detection for this host (off by default)">
            <input type="checkbox" {{if .CVEEnabled}}checked{{end}} onchange="postCVEEnabled('{{.ID}}', this.checked)"> CVE detection
          </label>{{end}}
          {{if and .CVESupported .CVEEnabled (gt .CVETotal 0)}}<button class="btn-sm" onclick="showCVEs('{{.ID}}')" title="View CVE details">CVEs ({{.CVETotal}})</button>{{end}}
          {{if .CompanionConnected}}
            <button class="btn-primary btn-sm" onclick="applyAction('{{.ID}}', 'upgrade')">Upgrade all</button>
            <button class="btn-warn btn-sm" onclick="applyAction('{{.ID}}', 'full-upgrade')">Full upgrade all</button>
            {{if .AgentUpdateAvailable}}
            <button class="btn-sm" onclick="postSelfUpdate('{{.ID}}', 'agent', '{{$.LatestVersion}}')" title="Update agent to {{$.LatestVersion}}">Update agent</button>
            {{end}}
            {{if and $.AggregatorUpdateAvailable .AggregatorPresent}}
            <button class="btn-sm" onclick="postSelfUpdate('{{.ID}}', 'aggregator', '{{$.LatestVersion}}')" title="Update aggregator to {{$.LatestVersion}}">Update aggregator</button>
            {{end}}
            {{if .CompanionUpdateAvailable}}
            <button class="btn-sm" onclick="postSelfUpdate('{{.ID}}', 'companion', '{{$.LatestVersion}}')" title="Update companion to {{$.LatestVersion}}">Update companion</button>
            {{end}}
          {{else}}
            <span class="badge badge-muted">install companion to enable apply</span>
          {{end}}
          <span style="flex:1"></span>
          <form method="post" action="/admin/agents/{{.ID}}/reject"><button class="btn-danger btn-sm">Revoke</button></form>
        </div>

        {{if .CompanionConnected}}{{if .Upgrades}}
        <details>
          <summary>Select packages to apply</summary>
          <form class="apply-form" onsubmit="return applyPackages(event, '{{.ID}}')">
            {{range .Upgrades}}
            <label><input type="checkbox" name="pkg" value="{{.Name}}"> {{if .Security}}<span class="pkg-sec">{{.Name}}</span>{{else}}{{.Name}}{{end}}</label>
            {{end}}
            <button type="submit" class="btn-primary btn-sm" style="margin-top:.35rem">Apply selected</button>
          </form>
        </details>
        {{end}}{{end}}

        <pre id="output-{{.ID}}" class="output-pane" data-agent-id="{{.ID}}"{{if .PendingActionID}} data-pending-action-id="{{.PendingActionID}}"{{end}}></pre>

        {{if .RecentResults}}
        <details>
          <summary>recent actions ({{len .RecentResults}})</summary>
          <ul class="results-list">
            {{range .RecentResults}}
            <li>
              <span style="font-family:monospace;font-size:.75rem">{{.CompletedAt}}</span>
              {{if .Success}}<span class="res-ok">success</span>{{else}}<span class="res-bad">failed</span>{{end}}
              {{.Message}}
            </li>
            {{end}}
          </ul>
        </details>
        {{end}}
      </div>
      {{end}}
      {{else}}
      <div class="empty">No approved hosts yet</div>
      {{end}}
    </div>

    {{if .Rejected}}
    <div class="section">
      <div class="section-head">
        <span class="section-title">Rejected</span>
        <span class="section-count">{{len .Rejected}}</span>
      </div>
      {{range .Rejected}}
      <div class="rejected-card">
        <div class="pending-info">
          <span class="host-name">{{.Hostname}}</span>
          <span class="host-id">{{.ShortID}}</span>
        </div>
        <div class="pending-actions">
          <form method="post" action="/admin/agents/{{.ID}}/approve"><button class="btn-success btn-sm">Approve</button></form>
          <form method="post" action="/admin/agents/{{.ID}}/forget" onsubmit="return confirm('Forget {{.Hostname}} permanently? It will have to re-enroll from scratch to come back.')"><button class="btn-danger btn-sm">Forget</button></form>
        </div>
      </div>
      {{end}}
    </div>
    {{end}}
  </div>

  <script>
    function getAdminApplySecret() {
      let secret = localStorage.getItem('adminApplySecret');
      if (!secret) {
        secret = prompt('Enter the aggregator\'s ADMIN_APPLY_SHARED_SECRET (see README):');
        if (secret) localStorage.setItem('adminApplySecret', secret);
      }
      return secret;
    }

    // Streams currently open for an agent's console. openLiveOutput keys
    // on this so it's idempotent: opening when a stream is already live
    // (e.g. an admin-events push arriving while the operator is already
    // watching that host) returns the existing EventSource instead of
    // double-subscribing and interleaving duplicated lines.
    const liveStreams = {};

    // resume=true keeps the pane's existing content instead of clearing it --
    // used when re-subscribing after a staged companion self-update's first
    // phase reports "done" but a follow-up ActionCompleteCompanionSwap is
    // about to stream on the same agent (see the 'done' handler below).
    function openLiveOutput(id, selfUpdateExpect, resume) {
      const pane = document.getElementById('output-' + id);
      if (!pane) return null;
      if (liveStreams[id] && liveStreams[id].readyState !== 2) return liveStreams[id];
      pane.style.display = 'block';
      if (!resume) pane.textContent = '';
      const baselinePromise = selfUpdateExpect ? null : fetchAgentVersionInfo(id).then(d => d ? d.last_seen : '');
      const es = new EventSource('/admin/agents/' + id + '/output/stream');
      liveStreams[id] = es;
      es.addEventListener('line', (e) => {
        const data = JSON.parse(e.data);
        pane.textContent += data.line + '\n';
        pane.scrollTop = pane.scrollHeight;
      });
      es.addEventListener('done', async (e) => {
        es.close();
        delete liveStreams[id];
        const data = JSON.parse(e.data);
        if (selfUpdateExpect && data.staged) {
          // Windows-only case: the companion staged a new binary but
          // can't restart itself, so the aggregator already pushed
          // ActionCompleteCompanionSwap to the agent for the same host
          // (by the time this SSE event reached the browser, that push
          // -- and its own outputHub.Begin -- already happened
          // server-side, synchronously, in the same request that ended
          // this stream). Re-subscribe to keep watching that instead of
          // treating this as the real end.
          pane.textContent += '--- staged -- continuing to the restart step ---\n';
          openLiveOutput(id, selfUpdateExpect, true);
          return;
        }
        if (selfUpdateExpect) {
          if (selfUpdateExpect.component === 'aggregator') {
            pane.textContent += '--- done -- aggregator is restarting, waiting for it to come back ---\n';
            // watchAggregatorRestart() is already polling /healthz; no extra poll here
          } else {
            pane.textContent += '--- done -- waiting for ' + selfUpdateExpect.component +
              ' to report version ' + selfUpdateExpect.targetVersion + ' ---\n';
            watchComponentVersion(id, selfUpdateExpect, pane);
          }
        } else {
          pane.textContent += '--- done -- waiting for the fresh report to land ---\n';
          watchReportUpdated(id, await baselinePromise, pane);
        }
      });
      es.addEventListener('disconnected', () => {
        pane.textContent += '--- companion disconnected -- waiting for it to come back ---\n';
        es.close();
        delete liveStreams[id];
      });
      return es;
    }

    function closeLiveOutput(id, es) {
      if (es) es.close();
      delete liveStreams[id];
      const pane = document.getElementById('output-' + id);
      if (pane) pane.style.display = 'none';
    }

    async function fetchAgentVersionInfo(id) {
      try {
        const resp = await fetch('/admin/agents/' + id + '/version', {cache: 'no-store'});
        if (resp.ok) return await resp.json();
      } catch (e) {}
      return null;
    }

    function watchComponentVersion(id, expect, pane) {
      const field = expect.component === 'companion' ? 'companion_version' : 'agent_version';
      let attempts = 0;
      const maxAttempts = 60;
      const poll = setInterval(async () => {
        attempts++;
        const data = await fetchAgentVersionInfo(id);
        if (data && data[field] === expect.targetVersion) {
          clearInterval(poll);
          location.reload();
          return;
        }
        if (attempts >= maxAttempts) {
          clearInterval(poll);
          pane.textContent += '--- still on the old version after 2 minutes -- reload manually once it catches up ---\n';
        }
      }, 2000);
    }

    function watchReportUpdated(id, baseline, pane) {
      let attempts = 0;
      const maxAttempts = 60;
      const poll = setInterval(async () => {
        attempts++;
        const data = await fetchAgentVersionInfo(id);
        if (data && data.last_seen && data.last_seen !== baseline) {
          clearInterval(poll);
          location.reload();
          return;
        }
        if (attempts >= maxAttempts) {
          clearInterval(poll);
          pane.textContent += '--- still showing pre-apply data after 2 minutes -- reload manually once the fresh report lands ---\n';
        }
      }, 2000);
    }

    async function postApply(id, body) {
      const secret = getAdminApplySecret();
      if (!secret) return;
      const es = openLiveOutput(id);
      try {
        const resp = await fetch('/admin/agents/' + id + '/apply', {
          method: 'POST',
          headers: {'Content-Type': 'application/json', 'X-Admin-Apply-Secret': secret},
          body: JSON.stringify(body),
        });
        if (!resp.ok) {
          closeLiveOutput(id, es);
          if (resp.status === 403) {
            localStorage.removeItem('adminApplySecret');
            alert('apply failed (403): wrong secret -- cleared it, try again with the correct value');
          } else {
            alert('apply failed (' + resp.status + '): ' + await resp.text());
          }
          return;
        }
      } catch (e) {
        closeLiveOutput(id, es);
        alert('apply failed: ' + e);
      }
    }
    function applyAction(id, type) {
      postApply(id, {type: type});
    }
    async function postCVEEnabled(id, enabled) {
      try {
        const resp = await fetch('/admin/agents/' + id + '/cve-enabled', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({enabled: enabled}),
        });
        if (!resp.ok) alert('CVE toggle failed: ' + await resp.text());
      } catch (e) { alert('CVE toggle failed: ' + e); }
    }
    function applyPackages(event, id) {
      event.preventDefault();
      const packages = Array.from(event.target.querySelectorAll('input[name=pkg]:checked')).map(i => i.value);
      if (packages.length === 0) {
        alert('select at least one package');
        return false;
      }
      postApply(id, {type: 'packages', packages: packages});
      return false;
    }
    async function showCVEs(id) {
      const modal = document.getElementById('cve-modal');
      const body = document.getElementById('cve-modal-body');
      body.innerHTML = 'Loading...';
      modal.style.display = 'flex';
      try {
        // find hostname from the page
        const hostCard = document.querySelector('[data-host-id="' + id + '"]');
        const hostname = hostCard ? hostCard.dataset.hostname : id;
        const resp = await fetch('/widgets/hosts/' + encodeURIComponent(hostname));
        if (!resp.ok) { body.innerHTML = 'Failed to load CVEs'; return; }
        const data = await resp.json();
        const vulns = data.vulnerabilities || {};
        const items = vulns.items || [];
        if (items.length === 0) { body.innerHTML = 'No CVEs reported.'; return; }
        let html = '<table style="width:100%;font-size:.8rem;border-collapse:collapse">';
        html += '<tr><th style="text-align:left">CVE</th><th>Severity</th><th>Package</th></tr>';
        for (const c of items) {
          const sev = c.severity || 'unknown';
          const color = sev === 'critical' ? 'var(--red-text)' : sev === 'high' ? 'var(--amber-text)' : '';
          html += '<tr><td>' + c.id + '</td><td style="color:' + color + '">' + sev + '</td><td>' + (c.package || '') + '</td></tr>';
        }
        html += '</table>';
        if (items.length < vulns.total) {
          html += '<p style="font-size:.75rem;opacity:.7;margin-top:.5rem">Showing ' + items.length + ' of ' + vulns.total + ' CVEs. Full list in JSON.</p>';
        }
        body.innerHTML = html;
      } catch (e) {
        body.innerHTML = 'Error: ' + e;
      }
    }
    function closeCVEModal() {
      document.getElementById('cve-modal').style.display = 'none';
    }
    async function forceRecheck(id) {
      const verboseBox = document.getElementById('verbose-' + id);
      const verbose = verboseBox ? verboseBox.checked : false;
      const es = openLiveOutput(id);
      try {
        const resp = await fetch('/admin/agents/' + id + '/recheck', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({verbose: verbose}),
        });
        if (!resp.ok) {
          closeLiveOutput(id, es);
          alert('recheck failed (' + resp.status + '): ' + await resp.text());
          return;
        }
      } catch (e) {
        closeLiveOutput(id, es);
        alert('recheck failed: ' + e);
      }
    }

    // One segmented control per host (On/Snooze/Off) reads its own
    // radios; the duration select only shows for Snooze, and changing it
    // re-posts. Immediate apply throughout — the page reloads on success
    // (or on failure, to resync the control with the stored state).
    function postNotifyMode(id) {
      const checked = document.querySelector('input[name="notify-' + id + '"]:checked');
      const mode = checked ? checked.value : 'on';
      const sel = document.getElementById('mutedur-' + id);
      if (sel) sel.hidden = (mode !== 'snooze');
      const body = {enabled: mode === 'on'};
      if (mode === 'snooze') body.mute_for = sel ? sel.value : '8h';
      postNotifyDown(id, body);
    }
    async function postNotifyDown(id, body) {
      try {
        const resp = await fetch('/admin/agents/' + id + '/notify-down', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify(body),
        });
        if (!resp.ok) {
          alert('notify change failed (' + resp.status + '): ' + await resp.text());
          location.reload();
          return;
        }
        location.reload();
      } catch (e) {
        alert('notify change failed: ' + e);
        location.reload();
      }
    }
    // Per-kind toggles (Updates / Results) beside the offline control:
    // same immediate-apply shape as postNotifyDown, one endpoint each.
    async function postNotifyPref(id, action, enabled) {
      try {
        const resp = await fetch('/admin/agents/' + id + '/' + action, {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({enabled: enabled}),
        });
        if (!resp.ok) {
          alert('notify change failed (' + resp.status + '): ' + await resp.text());
          location.reload();
        }
      } catch (e) {
        alert('notify change failed: ' + e);
        location.reload();
      }
    }
    // Fleet-wide switch + grace share one endpoint; both controls post
    // the full pair so a grace change while off (or vice versa) never
    // clobbers the other half.
    function postAlertSettings() {
      const checked = document.querySelector('input[name="alerts-global"]:checked');
      const sel = document.getElementById('alert-after');
      const body = {enabled: !checked || checked.value === 'on'};
      if (sel) body.after = sel.value;
      fetch('/admin/alert-settings', {
        method: 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body),
      }).then(async (resp) => {
        if (!resp.ok) {
          alert('alert settings failed (' + resp.status + '): ' + await resp.text());
        }
        location.reload();
      }).catch((e) => {
        alert('alert settings failed: ' + e);
        location.reload();
      });
    }
    async function postSelfUpdateChannel(channel) {
      const secret = getAdminApplySecret();
      if (!secret) return;
      try {
        const resp = await fetch('/admin/self-update-channel', {
          method: 'POST',
          headers: {'Content-Type': 'application/json', 'X-Admin-Apply-Secret': secret},
          body: JSON.stringify({channel: channel}),
        });
        if (!resp.ok) {
          if (resp.status === 403) {
            localStorage.removeItem('adminApplySecret');
            alert('channel switch failed (403): wrong secret -- cleared it, try again with the correct value');
          } else {
            alert('channel switch failed (' + resp.status + '): ' + await resp.text());
          }
          return;
        }
        const body = await resp.json();
        if (body.refresh_error) {
          // The channel switch itself succeeded, but the immediate refresh
          // that's supposed to make it visible right away didn't -- without
          // this, a transient failure here looks identical to "no update on
          // this channel" and can go unnoticed until the next scheduled
          // check (see SELF_UPDATE_CHECK_INTERVAL, default 24h).
          alert('channel switched to ' + channel + ', but refreshing the version check failed: ' + body.refresh_error + '\n\nThe page will still reload; retry the switch (or wait for the next scheduled check) to pick up the latest version.');
        }
        location.reload();
      } catch (e) {
        alert('channel switch failed: ' + e);
      }
    }

    const startingAggregatorVersion = "{{.AggregatorVersion}}";

    async function postSelfUpdate(id, component, targetVersion) {
      const secret = getAdminApplySecret();
      if (!secret) return;
      const expect = {component: component, targetVersion: targetVersion};
      const es = openLiveOutput(id, expect);
      try {
        const resp = await fetch('/admin/agents/' + id + '/self-update', {
          method: 'POST',
          headers: {'Content-Type': 'application/json', 'X-Admin-Apply-Secret': secret},
          body: JSON.stringify({component: component, target_version: targetVersion}),
        });
        if (!resp.ok) {
          closeLiveOutput(id, es);
          if (resp.status === 403) {
            localStorage.removeItem('adminApplySecret');
            alert('self-update failed (403): wrong secret -- cleared it, try again with the correct value');
          } else {
            alert('self-update failed (' + resp.status + '): ' + await resp.text());
          }
          return;
        }
        if (component === 'aggregator') {
          watchAggregatorRestart();
        }
      } catch (e) {
        closeLiveOutput(id, es);
        alert('self-update failed: ' + e);
      }
    }

    async function updateAll(component) {
      const secret = getAdminApplySecret();
      if (!secret) return;
      const sel = "button[onclick*=\"postSelfUpdate(\"][onclick*=\"'" + component + "'\"]";
      const btns = Array.from(document.querySelectorAll(sel));
      if (btns.length === 0) { alert('No out-of-sync ' + component + 's to update.'); return; }
      if (!confirm('Trigger self-update for ' + btns.length + ' ' + component + '(s) to {{.LatestVersion}}?')) return;
      try {
        const resp = await fetch('/admin/self-update-all', {
          method: 'POST',
          headers: {'Content-Type': 'application/json', 'X-Admin-Apply-Secret': secret},
          body: JSON.stringify({component: component, target_version: '{{.LatestVersion}}'}),
        });
        if (!resp.ok) {
          if (resp.status === 403) { localStorage.removeItem('adminApplySecret'); alert('failed (403): wrong secret'); }
          else alert('fleet update failed (' + resp.status + '): ' + await resp.text());
          return;
        }
        const data = await resp.json();
        for (const a of (data.actions || [])) openLiveOutput(a.id, {component: component, targetVersion: '{{.LatestVersion}}'});
      } catch (e) { alert('fleet update failed: ' + e); }
    }

    function watchAggregatorRestart() {
      const banner = document.getElementById('restartBanner');
      banner.style.display = 'block';
      let attempts = 0;
      const maxAttempts = 60;
      const poll = setInterval(async () => {
        attempts++;
        try {
          const resp = await fetch('/healthz', {cache: 'no-store'});
          if (resp.ok) {
            const data = await resp.json();
            if (data.version && data.version !== startingAggregatorVersion) {
              clearInterval(poll);
              location.reload();
              return;
            }
          }
        } catch (e) {}
        if (attempts >= maxAttempts) {
          clearInterval(poll);
          banner.textContent = 'Aggregator restart is taking longer than expected -- reload manually once it\'s back.';
        }
      }, 2000);
    }

    document.querySelectorAll('[data-pending-action-id]').forEach((pane) => {
      openLiveOutput(pane.dataset.agentId);
    });

    // Live admin updates: when any agent reports new status behind the
    // scenes, the server pushes a registry event via SSE. The page reloads
    // to show the fresh data. Polling + visibility handling covers the
    // "left the screen / locked computer" case where the SSE was frozen
    // or dropped while the tab was backgrounded.
    (function() {
      let esAdmin = null;
      let reconnectDelay = 1000;
      let lastHostsSnapshot = null;
      let pollingTimer = null;

      async function pollHostsOnce() {
        try {
          const resp = await fetch('/widgets/hosts', {cache: 'no-store'});
          if (!resp.ok) return false;
          const data = await resp.json();
          const serialized = JSON.stringify(data);
          if (lastHostsSnapshot === null) {
            lastHostsSnapshot = serialized;
            return false;
          }
          if (serialized !== lastHostsSnapshot) {
            location.reload();
            return true;
          }
        } catch (e) {}
        return false;
      }

      function scheduleReconnect() {
        if (reconnectDelay > 30000) reconnectDelay = 30000;
        setTimeout(connectAdminStream, reconnectDelay);
        reconnectDelay *= 2;
      }

      function connectAdminStream() {
        if (esAdmin) { try { esAdmin.close(); } catch(e) {} }
        esAdmin = new EventSource('/admin/events');
        esAdmin.addEventListener('registry', () => {
          location.reload();
        });
        esAdmin.addEventListener('action', (e) => {
          // An action was pushed to a host from outside this tab's click
          // -- Telegram apply-all button, the apply API, a self-update,
          // another tab. Open its console right now instead of waiting
          // for the next reload; openLiveOutput replays whatever the
          // host already streamed, and returns the existing stream
          // untouched if a console is already open for that host.
          try {
            const data = JSON.parse(e.data);
            const pane = document.getElementById('output-' + data.agent_id);
            if (!pane) return;
            const wasOpen = pane.style.display === 'block';
            const esAction = openLiveOutput(data.agent_id);
            if (esAction && !wasOpen) {
              pane.textContent += '--- action pushed (e.g. via Telegram) -- streaming live ---\n';
            }
          } catch (err) {}
        });
        esAdmin.onopen = () => { reconnectDelay = 1000; };
        esAdmin.onerror = () => {
          try { esAdmin.close(); } catch(e) {}
          scheduleReconnect();
        };
      }

      connectAdminStream();
      // Prime snapshot without triggering reload.
      pollHostsOnce();
      // Fallback polling every 30s — catches missed SSE while tab was frozen.
      pollingTimer = setInterval(pollHostsOnce, 30000);

      document.addEventListener('visibilitychange', () => {
        if (!document.hidden) {
          // Tab became visible after sleep / lock: reconnect SSE if needed
          // and immediately check for missed updates.
          if (!esAdmin || esAdmin.readyState === 2) {
            connectAdminStream();
          }
          pollHostsOnce();
        }
      });
      window.addEventListener('online', () => {
        connectAdminStream();
        pollHostsOnce();
      });
    })();
  </script>
  <div id="cve-modal" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.6);z-index:1000;align-items:center;justify-content:center" onclick="if(event.target===this)closeCVEModal()">
    <div style="background:var(--surface);border-radius:.5rem;padding:1.5rem;max-width:700px;width:90%;max-height:80vh;overflow:auto">
      <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:1rem">
        <strong>CVE Details</strong>
        <button class="btn-sm" onclick="closeCVEModal()">Close</button>
      </div>
      <div id="cve-modal-body"></div>
    </div>
  </div>
</body>
</html>
`
