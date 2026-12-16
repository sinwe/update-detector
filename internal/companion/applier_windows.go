//go:build windows

package companion

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

func init() {
	registerApplier(&windowsApplier{})
}

// windowsApplier is the sole registered Applier on Windows. Windows
// Update is the primary, required target -- the same primary/optional
// relationship internal/checker/windows/windows.go's own Check already
// established for detection -- with winget (delegated to wingetApplier)
// as an optional, best-effort supplement: a winget failure is folded
// into the returned output as a warning, never turned into this
// method's own error, since winget not working (e.g. under LocalSystem,
// see README.md) must never block applying real Windows Update items.
type windowsApplier struct{}

// Packages installs each requested name: names carrying a "(KBnnnnnnn)"
// or "{updateid-guid}" marker (see splitPackageNames) are installed via
// the Windows Update Agent API's own download-then-install flow
// (installWindowsUpdates, the same COM interface windowsupdate.go's
// detection side already uses); everything else is delegated to
// wingetApplier (`winget upgrade --id <name>`), the only other package
// source this checker currently knows about, since a winget-sourced name
// never carries either marker.
func (w *windowsApplier) Packages(ctx context.Context, names []string) (string, error) {
	kbs, updateIDs, wingetNames := splitPackageNames(names)

	var combined strings.Builder
	var err error

	if len(kbs) > 0 || len(updateIDs) > 0 {
		out, wuErr := installWindowsUpdates(ctx, kbs, updateIDs)
		combined.WriteString(out)
		err = wuErr
	}

	if len(wingetNames) > 0 {
		out, wingetErr := (&wingetApplier{}).Packages(ctx, wingetNames)
		if combined.Len() > 0 {
			combined.WriteString("\n")
		}
		combined.WriteString(out)
		switch {
		case wingetErr == nil:
			// nothing more to do
		case err == nil && (len(kbs) > 0 || len(updateIDs) > 0):
			// Windows Update work was *also* requested alongside these
			// winget-sourced names, and it succeeded -- report this
			// failure as a note, not this call's own error, so a real
			// Windows Update success isn't papered over as an overall
			// failure just because an unrelated winget item also failed.
			combined.WriteString(fmt.Sprintf("\n(winget-sourced item(s) also failed, see above: %v)", wingetErr))
		default:
			// Nothing but winget-sourced names were requested (or the
			// Windows Update work requested alongside them also
			// failed) -- for *this* request, winget working is the
			// whole story, so its failure genuinely is this call's own
			// error, not something to swallow as "non-fatal" (that
			// label only applies when winget is truly supplementary to
			// other, successful work, which isn't the case here).
			// Confirmed live: a request for a winget-sourced item on a
			// companion that declined the winget account setup (see
			// install.bat/README) fails with exactly this -- explained
			// explicitly rather than left as a bare exec error, since
			// "why is it even trying winget" is exactly what that looks
			// like from the outside.
			if errors.Is(wingetErr, exec.ErrNotFound) {
				err = fmt.Errorf("%w -- this service isn't configured to run as an account winget works for; re-run install.bat and accept the winget account prompt for this service to fix", wingetErr)
			} else {
				err = wingetErr
			}
		}
	}

	return combined.String(), err
}

// Upgrade installs every currently pending Windows Update, then
// best-effort runs `winget upgrade --all` too (output appended, its own
// failure never turned into this call's error -- see this type's own
// doc comment).
func (w *windowsApplier) Upgrade(ctx context.Context) (string, error) {
	out, err := installAllPendingWindowsUpdates(ctx)
	if wingetOut, wingetErr := (&wingetApplier{}).Upgrade(ctx); wingetErr != nil {
		out += fmt.Sprintf("\nwinget (supplementary, non-fatal): %v\n%s", wingetErr, wingetOut)
	} else {
		out += "\n" + wingetOut
	}
	return out, err
}

// FullUpgrade is identical to Upgrade -- neither Windows Update nor
// winget has a dist-upgrade/major-version-step equivalent, the same
// semantic gap wingetApplier's own FullUpgrade already documents.
func (w *windowsApplier) FullUpgrade(ctx context.Context) (string, error) {
	return w.Upgrade(ctx)
}

// installWindowsUpdates downloads and installs only the updates whose
// own KBArticleIDs intersect kbs, or whose own Identity.UpdateID is in
// updateIDs (used for the rare update with no KB at all -- see
// splitPackageNames). Either slice may be empty; at least one is not.
func installWindowsUpdates(ctx context.Context, kbs, updateIDs []string) (string, error) {
	var b strings.Builder
	b.WriteString("$targets = New-Object -ComObject Microsoft.Update.UpdateColl\n")
	if len(kbs) > 0 {
		quoted := make([]string, len(kbs))
		for i, kb := range kbs {
			quoted[i] = "'" + kb + "'"
		}
		fmt.Fprintf(&b, `
$kbFilter = @(%s)
foreach ($u in $result.Updates) {
  foreach ($kb in $u.KBArticleIDs) {
    if ($kbFilter -contains $kb) { $targets.Add($u) | Out-Null; break }
  }
}
`, strings.Join(quoted, ","))
	}
	if len(updateIDs) > 0 {
		quoted := make([]string, len(updateIDs))
		for i, id := range updateIDs {
			quoted[i] = "'" + id + "'"
		}
		fmt.Fprintf(&b, `
$idFilter = @(%s)
foreach ($u in $result.Updates) {
  if ($idFilter -contains $u.Identity.UpdateID.ToString()) { $targets.Add($u) | Out-Null }
}
`, strings.Join(quoted, ","))
	}
	return runWindowsUpdateInstall(ctx, b.String())
}

// installAllPendingWindowsUpdates downloads and installs every update
// currently reported by the same search windowsupdate.go's own
// detection uses (IsInstalled=0 and IsHidden=0) -- no KB filter.
func installAllPendingWindowsUpdates(ctx context.Context) (string, error) {
	return runWindowsUpdateInstall(ctx, `
$targets = New-Object -ComObject Microsoft.Update.UpdateColl
foreach ($u in $result.Updates) { $targets.Add($u) | Out-Null }
`)
}

// runWindowsUpdateInstall runs the shared search-download-install
// sequence, with selectTargets (a PowerShell fragment referencing
// $result.Updates, set by the shared preamble below) filling in
// $targets. Download() and Install() are the synchronous COM calls (not
// BeginDownload/BeginInstall) -- deliberate, since this whole operation
// is itself already run in its own goroutine by execute.go's caller,
// with no fixed timeout on ctx (same as apt-get's own dist-upgrade,
// which can also run for many minutes).
//
// Checks two of the three reboot-pending registry keys
// internal/checker/windows/reboot.go's own checkRebootRequired reads
// first, before even searching -- deliberately only the two that are
// actually specific to CBS/Windows Update servicing (RebootPending,
// WindowsUpdate's own RebootRequired), not that function's third check
// (Session Manager's PendingFileRenameOperations). That one is a
// generic, OS-wide "something -- anything -- has a pending rename on
// next boot" signal, useful for the checker's own informational
// reboot_required status but confirmed live to be the wrong thing to
// gate a Windows-Update-specific install on: a real host's
// PendingFileRenameOperations was still tripped by an unrelated,
// pre-existing Microsoft Store/Gaming Services entry
// (gamingservicesproxy_11.dll) that had nothing to do with Windows
// Update at all, and survived an actual reboot -- gating installs on it
// would have blocked every future Windows Update install indefinitely,
// for a condition that may never clear on its own. Using it here would
// have been a worse regression than not checking at all.
//
// Deliberately plain registry reads, not Microsoft.Update.SystemInfo's
// own COM RebootRequired property (the obvious, more "native" choice) --
// confirmed live, instantiating that specific COM class fails outright
// with E_ACCESSDENIED for a non-elevated caller, unlike
// Microsoft.Update.Session (used below, already proven working from
// this same companion) or these registry keys (already proven working
// from the checker's own detection side) -- reusing what's already known
// to work beats trusting an untested COM object's own access
// requirements.
//
// IUpdateDownloadResult/IInstallationResult.ResultCode uses the
// OperationResultCode enum: 2 (orcSucceeded) and 3
// (orcSucceededWithErrors) are both treated as success here -- a
// multi-update batch partially succeeding is still real, useful
// progress, the same "still worth reporting, not a hard failure"
// posture install.sh's own apt-get autoremove step already takes.
// 0/1/4/5 (NotStarted/InProgress/Failed/Aborted) are real failures --
// on one of those, the aggregate HResult and each target's own
// individual GetUpdateResult(i) (ResultCode + HResult) are also printed,
// since the bare aggregate ResultCode alone (as confirmed live) gives no
// indication of the actual underlying cause. The script translates every
// numeric code into plain English (keeping the raw code for support logs)
// so the streamed console output is readable without a lookup table.
func runWindowsUpdateInstall(ctx context.Context, selectTargets string) (string, error) {
	script := `
$ErrorActionPreference = 'Stop'

$rebootPending = $false
if (Test-Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending') { $rebootPending = $true }
if (Test-Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired') { $rebootPending = $true }
if ($rebootPending) {
  Write-Error 'a reboot is already pending from a previously installed update -- Windows Update refuses to install anything further until this host reboots; reboot it, then retry'
  exit 1
}

$session = New-Object -ComObject Microsoft.Update.Session
$searcher = $session.CreateUpdateSearcher()
$result = $searcher.Search('IsInstalled=0 and IsHidden=0')
` + selectTargets + `
# Turn Windows Update's numeric codes into something a human can act on.
# ResultCode is the OperationResultCode enum (0 not started, 1 in progress,
# 2 succeeded, 3 succeeded with errors, 4 failed, 5 aborted); HResult is the
# underlying error (0x8024xxxx / 0x8007xxxx). The raw code is always kept
# alongside the friendly text so a support log still has the real value.
function Describe-Result([int]$code) {
  switch ($code) {
    0 { 'did not start' }
    1 { 'is still in progress' }
    2 { 'succeeded' }
    3 { 'finished with some errors' }
    4 { 'failed' }
    5 { 'was aborted' }
    default { "returned an unknown result ($code)" }
  }
}
function Describe-HResult($hr) {
  $hex = '0x{0:X8}' -f $hr
  switch ($hex) {
    '0x8024402C' { return " ($hex -- Windows Update could not be reached; check DNS/proxy settings)" }
    '0x8024401C' { return " ($hex -- Windows Update timed out; try again)" }
    '0x80240017' { return " ($hex -- update not applicable to this system)" }
    '0x80240034' { return " ($hex -- download failed; check network and disk space)" }
    '0x80070005' { return " ($hex -- access denied; the companion must run elevated)" }
    '0x80070643' { return " ($hex -- the installer failed; retry, or free up disk space)" }
  }
  return " ($hex)"
}

if ($targets.Count -eq 0) {
  Write-Output 'No matching pending updates found (already installed, or not currently offered).'
  exit 0
}
Write-Output ("Found {0} update(s) to apply:" -f $targets.Count)
for ($i = 0; $i -lt $targets.Count; $i++) {
  Write-Output ("  [{0}] {1}" -f ($i + 1), $targets.Item($i).Title)
}
Write-Output ''
Write-Output 'Downloading (this can take a while; keep the host powered on)...'
$downloader = $session.CreateUpdateDownloader()
$downloader.Updates = $targets
$downloadResult = $downloader.Download()
$downloadCode = [int]$downloadResult.ResultCode
Write-Output ("Download {0} (result code {1})." -f (Describe-Result $downloadCode), $downloadCode)
if ($downloadCode -eq 4 -or $downloadCode -eq 5) {
  Write-Output ("  error{0}" -f (Describe-HResult $downloadResult.HResult))
  Write-Error 'Download failed -- nothing was installed. Fix the error above, then retry.'
  exit 1
}
if ($downloadCode -eq 3) {
  Write-Output '  Some updates had download errors; install will report them per update.'
}
Write-Output ''
Write-Output 'Installing (this can take a while; keep the host powered on)...'
$installer = $session.CreateUpdateInstaller()
$installer.Updates = $targets
$installResult = $installer.Install()
$installCode = [int]$installResult.ResultCode
Write-Output ("Install {0} (result code {1})." -f (Describe-Result $installCode), $installCode)
if ($installCode -eq 3 -or $installCode -eq 4 -or $installCode -eq 5) {
  Write-Output ("  overall error{0}" -f (Describe-HResult $installResult.HResult))
  Write-Output '  Per-update details:'
  for ($i = 0; $i -lt $targets.Count; $i++) {
    $ur = $installResult.GetUpdateResult($i)
    Write-Output ("    [{0}] {1}" -f ($i + 1), $targets.Item($i).Title)
    Write-Output ("        install {0} (result code {1}){2}" -f (Describe-Result ([int]$ur.ResultCode)), [int]$ur.ResultCode, (Describe-HResult $ur.HResult))
  }
}
if ($installResult.RebootRequired) {
  Write-Output 'A restart is required to finish applying these updates.'
} else {
  Write-Output 'No restart is needed.'
}
if ($installCode -eq 4 -or $installCode -eq 5) {
  Write-Error 'Install failed -- some updates may not have been applied. See the details above.'
  exit 1
}
Write-Output 'Done.'
`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	out, err := runCapped(ctx, cmd)
	if err != nil {
		return out, fmt.Errorf("windows update install: %w", err)
	}
	return out, nil
}
