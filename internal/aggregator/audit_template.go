package aggregator

import (
	"html/template"
	"io"
	"net/http"
	"time"

	"update-detector/internal/version"
)

// auditPageLimit caps how many entries /admin/audit renders. The log
// retains more (auditMaxEntries); the page is for eyeballing recent
// comings and goings, not forensics over the full file.
const auditPageLimit = 200

// SetAuditLog attaches the presence audit trail for /admin/audit. The
// same AuditLog instance is handed to the PresenceWatcher, which is
// the only writer. Called once at startup.
func (s *Server) SetAuditLog(l *AuditLog) {
	s.auditLog = l
}

type auditEntryView struct {
	Time     string
	Hostname string
	Event    string
	Notified bool
	Reason   string
}

type auditPageData struct {
	AggregatorVersion string
	Entries           []auditEntryView
}

// handleAdminAudit serves GET /admin/audit: every observed
// online/offline transition, newest first, including the ones that
// sent nothing because the host's alerts are off, snoozed, or the
// fleet switch is off. Same trust model as the rest of /admin.
func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data := auditPageData{AggregatorVersion: version.Version}
	if s.auditLog != nil {
		for _, ev := range s.auditLog.Entries(auditPageLimit) {
			data.Entries = append(data.Entries, auditEntryView{
				Time:     ev.Time.Format(time.RFC3339),
				Hostname: ev.Hostname,
				Event:    auditEventLabel(ev.Event),
				Notified: ev.Notified,
				Reason:   ev.Reason,
			})
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := renderAuditPage(w, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// auditEventLabel renders an audit event name for the page. Unknown
// names (a newer aggregator wrote the file) pass through as-is.
func auditEventLabel(event string) string {
	switch event {
	case AuditOffline:
		return "went offline"
	case AuditOfflineAlert:
		return "offline alert sent"
	case AuditOnline:
		return "back online"
	default:
		return event
	}
}

// auditTemplate is the standalone /admin/audit page, kept apart from
// adminTemplateSrc like the notifications page.
var auditTemplate = template.Must(template.New("audit").Parse(auditTemplateSrc))

func renderAuditPage(w io.Writer, data auditPageData) error {
	return auditTemplate.Execute(w, data)
}

const auditTemplateSrc = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Audit log — Update Detector</title>
  <style>
    :root {
      --bg: #f8f9fa; --surface: #fff; --border: #e9ecef; --border-strong: #dee2e6;
      --text: #212529; --text-secondary: #868e96; --text-muted: #adb5bd;
      --green-bg: #d3f9d8; --green-text: #2b8a3e;
      --red-bg: #ffe3e3; --red-text: #c92a2a;
      --blue-text: #364fc7;
      --radius: 10px; --radius-sm: 6px;
      --shadow: 0 1px 3px rgba(0,0,0,.06), 0 1px 2px rgba(0,0,0,.04);
    }
    @media(prefers-color-scheme:dark) {
      :root {
        --bg: #1a1b1e; --surface: #25262b; --border: #2c2e33; --border-strong: #373a40;
        --text: #e9ecef; --text-secondary: #a6a7ab; --text-muted: #6c6f75;
        --green-bg: #1c2b1e; --green-text: #69db7c;
        --red-bg: #2b1a1a; --red-text: #ff8787;
        --blue-text: #74c0fc;
      }
    }
    * { box-sizing: border-box; }
    body {
      margin: 0; padding: 1.5rem 1rem 3rem; background: var(--bg); color: var(--text);
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
      font-size: 14px; line-height: 1.5;
    }
    .container { max-width: 880px; margin: 0 auto; }
    .header { display: flex; align-items: baseline; justify-content: space-between; gap: 1rem; flex-wrap: wrap; margin-bottom: 1.25rem; }
    h1 { font-size: 1.25rem; margin: 0; display: flex; align-items: center; gap: .5rem; }
    .version-badge {
      font-size: .688rem; font-weight: 500; color: var(--text-secondary);
      background: var(--surface); border: 1px solid var(--border);
      padding: .1rem .4rem; border-radius: 999px;
    }
    a { color: var(--blue-text); }
    .note { color: var(--text-secondary); font-size: .875rem; margin-bottom: 1rem; }
    .card { background: var(--surface); border: 1px solid var(--border); border-radius: var(--radius); box-shadow: var(--shadow); overflow-x: auto; }
    table { border-collapse: collapse; width: 100%; }
    th, td { text-align: left; padding: .5rem .75rem; border-bottom: 1px solid var(--border); white-space: nowrap; }
    th { font-size: .75rem; text-transform: uppercase; letter-spacing: .04em; color: var(--text-secondary); }
    td.reason { white-space: normal; color: var(--text-secondary); }
    .badge { font-size: .688rem; font-weight: 600; padding: .1rem .45rem; border-radius: 999px; }
    .badge-sent { background: var(--green-bg); color: var(--green-text); }
    .badge-silent { background: var(--red-bg); color: var(--red-text); }
    .empty { padding: 2rem; text-align: center; color: var(--text-muted); }
  </style>
</head>
<body>
<div class="container">
  <div class="header">
    <h1>🧾 Audit log <span class="version-badge">{{.AggregatorVersion}}</span></h1>
    <a href="/admin">← Dashboard</a>
  </div>
  <p class="note">Every observed online/offline transition, newest first — including hosts whose
  offline alerts are off or snoozed, and flaps that recovered within the grace period.
  “Notified” marks the entries that actually sent a message.</p>
  <div class="card">
    {{if .Entries}}
    <table>
      <thead><tr><th>Time</th><th>Host</th><th>Event</th><th>Notified</th><th>Detail</th></tr></thead>
      <tbody>
      {{range .Entries}}
        <tr>
          <td>{{.Time}}</td>
          <td>{{.Hostname}}</td>
          <td>{{.Event}}</td>
          <td>{{if .Notified}}<span class="badge badge-sent">sent</span>{{else}}<span class="badge badge-silent">silent</span>{{end}}</td>
          <td class="reason">{{.Reason}}</td>
        </tr>
      {{end}}
      </tbody>
    </table>
    {{else}}
    <div class="empty">No transitions recorded yet</div>
    {{end}}
  </div>
</div>
</body>
</html>
`
