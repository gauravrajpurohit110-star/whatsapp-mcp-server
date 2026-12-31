package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"whatsapp-mcp/internal/util"
)

type ContactPermission struct {
	Name                 string `json:"name"`
	AlwaysAllowRead      bool   `json:"always_allow_read"`
	AlwaysAllowSend      bool   `json:"always_allow_send"`
	AlwaysAllowSendFiles bool   `json:"always_allow_send_files,omitempty"`
}

type rawWhitelist struct {
	AllowAllGroupsRead bool                         `json:"allow_all_groups_read"`
	Contacts           map[string]ContactPermission `json:"contacts"`
}

type WhitelistConfig struct {
	AllowAllGroupsRead bool                         `json:"allow_all_groups_read"`
	Contacts           map[string]ContactPermission `json:"contacts"`
	mu                 sync.RWMutex
}

var popupMu sync.Mutex

// NormalizePhone strips AD suffixes, domain suffixes, and non-digits.
// Set WHATSAPP_DEFAULT_COUNTRY_CODE (e.g. "91" or "1") to auto-prefix 10-digit local numbers.
func NormalizePhone(phone string) string {
	return util.NormalizePhone(phone)
}

func isSpecialJID(target string) bool { return util.IsSpecialJID(target) }
func isGroupJID(target string) bool   { return util.IsGroupJID(target) }
func isLIDJID(target string) bool     { return util.IsLIDJID(target) }
func isPhoneLike(target string) bool  { return util.IsPhoneLike(target) }

func canonicalKey(key string) string {
	trimmed := util.StripADDevice(key)
	if isPhoneLike(trimmed) {
		return NormalizePhone(trimmed)
	}
	return trimmed
}

type WhitelistSnapshot struct {
	AllowAllGroupsRead bool                         `json:"allow_all_groups_read"`
	Contacts           map[string]ContactPermission `json:"contacts"`
}

// Snapshot returns a race-free, lock-free deep copy of the whitelist configuration.
func (w *WhitelistConfig) Snapshot() WhitelistSnapshot {
	w.mu.RLock()
	defer w.mu.RUnlock()
	copied := make(map[string]ContactPermission, len(w.Contacts))
	for k, v := range w.Contacts {
		copied[k] = v
	}
	return WhitelistSnapshot{
		AllowAllGroupsRead: w.AllowAllGroupsRead,
		Contacts:           copied,
	}
}

// MarshalJSON locks the whitelist while copying Contacts so concurrent marshaling is race-free.
func (w *WhitelistConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(w.Snapshot())
}

func LoadWhitelist(path string) (*WhitelistConfig, error) {
	cfg := &WhitelistConfig{
		AllowAllGroupsRead: true,
		Contacts:           make(map[string]ContactPermission),
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}

	var raw rawWhitelist
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("error parsing whitelist json: %w", err)
	}

	cfg.AllowAllGroupsRead = raw.AllowAllGroupsRead
	if raw.Contacts != nil {
		for k, v := range raw.Contacts {
			ck := canonicalKey(k)
			if ck == "" {
				continue
			}
			// Keep existing normalized key if already set; otherwise store under canonical key
			if _, exists := cfg.Contacts[ck]; !exists {
				cfg.Contacts[ck] = v
			} else if strings.TrimSpace(k) == ck {
				cfg.Contacts[ck] = v
			}
		}
	}
	return cfg, nil
}

func (w *WhitelistConfig) saveLocked(path string) error {
	data, err := json.MarshalIndent(rawWhitelist{
		AllowAllGroupsRead: w.AllowAllGroupsRead,
		Contacts:           w.Contacts,
	}, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, "whitelist-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if err := tmp.Chmod(0600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	var renameErr error
	for attempt := 0; attempt < 3; attempt++ {
		if renameErr = os.Rename(tmpName, path); renameErr == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = os.Remove(tmpName)
	return renameErr
}

func (w *WhitelistConfig) Save(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.saveLocked(path)
}

func (w *WhitelistConfig) findContactLocked(target string) (string, *ContactPermission) {
	trimmed := util.StripADDevice(target)
	if trimmed == "" {
		return "", nil
	}
	lowerTarget := strings.ToLower(trimmed)
	isJID := strings.Contains(trimmed, "@")
	cleanTarget := ""
	if isPhoneLike(trimmed) {
		cleanTarget = NormalizePhone(trimmed)
	}

	if info, ok := w.Contacts[trimmed]; ok {
		infCopy := info
		return trimmed, &infCopy
	}
	if cleanTarget != "" {
		if info, ok := w.Contacts[cleanTarget]; ok {
			infCopy := info
			return cleanTarget, &infCopy
		}
	}

	for key, info := range w.Contacts {
		if strings.TrimSpace(key) == "" {
			continue
		}
		if strings.EqualFold(key, trimmed) ||
			(cleanTarget != "" && len(cleanTarget) >= 7 && canonicalKey(key) == cleanTarget) ||
			(!isJID && lowerTarget != "" && info.Name != "" && strings.EqualFold(info.Name, lowerTarget)) {
			infCopy := info
			return key, &infCopy
		}
	}
	return "", nil
}

func (w *WhitelistConfig) findMatchingKeysLocked(targets ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range targets {
		trimmed := util.StripADDevice(t)
		if trimmed == "" {
			continue
		}
		clean := ""
		if isPhoneLike(trimmed) {
			clean = NormalizePhone(trimmed)
		}
		for key := range w.Contacts {
			if seen[key] {
				continue
			}
			if strings.EqualFold(key, trimmed) || (clean != "" && len(clean) >= 7 && canonicalKey(key) == clean) {
				seen[key] = true
				out = append(out, key)
			}
		}
	}
	return out
}

// IsReadAllowed checks without prompting whether reading a chat is pre-approved.
func (w *WhitelistConfig) IsReadAllowed(target string) bool {
	return w.IsReadAllowedAny(target)
}

// IsReadAllowedAny checks without prompting whether any alias of a chat is pre-approved for reading.
func (w *WhitelistConfig) IsReadAllowedAny(targets ...string) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()

	for _, t := range targets {
		if isGroupJID(t) && w.AllowAllGroupsRead {
			return true
		}
	}
	for _, t := range targets {
		if _, info := w.findContactLocked(t); info != nil && info.AlwaysAllowRead {
			return true
		}
	}
	return false
}

// PromptFunc can be overridden in tests to avoid spawning a desktop dialog.
var PromptFunc = promptGuardrailPopup

// CheckPermission enforces strict guardrails for read_chat, send_message, send_document, write_file, and update_whitelist.
func (w *WhitelistConfig) CheckPermission(action string, target string, preview string, whitelistPath string) (bool, string) {
	return w.CheckPermissionWithAliases(action, target, nil, "", preview, whitelistPath)
}

// CheckPermissionWithDisplayName displays a resolved human-readable contact/group name in the popup.
func (w *WhitelistConfig) CheckPermissionWithDisplayName(action string, target string, displayHint string, preview string, whitelistPath string) (bool, string) {
	return w.CheckPermissionWithAliases(action, target, nil, displayHint, preview, whitelistPath)
}

// CheckPermissionWithAliases checks permissions across target and all resolved @lid/@s.whatsapp.net aliases.
// - read_chat on groups is allowed when AllowAllGroupsRead is true.
// - send_document checks AlwaysAllowSendFiles (never covered by plain text AlwaysAllowSend).
// - write_file and update_whitelist can never be permanently bypassed via whitelist entries.
func (w *WhitelistConfig) CheckPermissionWithAliases(action string, target string, aliases []string, displayHint string, preview string, whitelistPath string) (bool, string) {
	trimmedTarget := util.StripADDevice(target)
	if trimmedTarget == "" {
		return false, "Empty target denied by guardrail."
	}

	candidates := make([]string, 0, len(aliases)+1)
	candidates = append(candidates, trimmedTarget)
	for _, a := range aliases {
		if s := util.StripADDevice(a); s != "" && s != trimmedTarget {
			candidates = append(candidates, s)
		}
	}

	w.mu.RLock()
	isGroup := isGroupJID(trimmedTarget)
	if action == "read_chat" && isGroup && w.AllowAllGroupsRead {
		w.mu.RUnlock()
		return true, "Group reading is unconditionally allowed."
	}

	var matchedKey string
	var contactInfo *ContactPermission
	for _, c := range candidates {
		if k, info := w.findContactLocked(c); info != nil {
			matchedKey = k
			contactInfo = info
			break
		}
	}

	realName := strings.TrimSpace(displayHint)
	savedName := ""
	if contactInfo != nil {
		savedName = strings.TrimSpace(contactInfo.Name)
	}
	displayName := realName
	if savedName != "" {
		if realName != "" && !strings.EqualFold(savedName, realName) {
			displayName = fmt.Sprintf("%s (WA: %s)", savedName, realName)
		} else {
			displayName = savedName
		}
	}
	if displayName == "" {
		displayName = trimmedTarget
	}

	if contactInfo != nil {
		switch action {
		case "read_chat":
			if contactInfo.AlwaysAllowRead {
				w.mu.RUnlock()
				return true, fmt.Sprintf("Always allowed reading for %s.", displayName)
			}
		case "send_message":
			if contactInfo.AlwaysAllowSend {
				w.mu.RUnlock()
				return true, fmt.Sprintf("Always allowed sending to %s.", displayName)
			}
		case "send_document":
			if contactInfo.AlwaysAllowSendFiles {
				w.mu.RUnlock()
				return true, fmt.Sprintf("Always allowed sending files to %s.", displayName)
			}
		}
	}
	w.mu.RUnlock()

	decision := PromptFunc(action, displayName, trimmedTarget, preview)
	switch decision {
	case "once":
		return true, "Permission granted for this request only."
	case "always":
		if action == "update_whitelist" {
			return true, "Whitelist permission change approved by user."
		}
		if action == "write_file" {
			// Custom write destinations are strictly one-time approval.
			return true, "Custom download path approved for this request only."
		}

		storeKey := matchedKey
		if storeKey == "" {
			storeKey = canonicalKey(trimmedTarget)
		}

		// Store real contact name when known; leave blank rather than persisting a raw JID/phone as name.
		persistName := realName
		if persistName == "" {
			persistName = savedName
		}
		if persistName == trimmedTarget || persistName == formatDisplayTarget(trimmedTarget) {
			persistName = ""
		}

		// Atomic snapshot -> update -> save -> rollback under a single lock.
		w.mu.Lock()
		prev, hadPrev := w.Contacts[storeKey]
		cur := prev
		if !hadPrev {
			cur = ContactPermission{Name: persistName}
		} else if persistName != "" && cur.Name == "" {
			cur.Name = persistName
		}
		switch action {
		case "read_chat":
			cur.AlwaysAllowRead = true
		case "send_message":
			cur.AlwaysAllowSend = true
		case "send_document":
			cur.AlwaysAllowSendFiles = true
		default:
			w.mu.Unlock()
			return false, fmt.Sprintf("Unsupported action %q denied by guardrail.", action)
		}
		w.Contacts[storeKey] = cur
		if whitelistPath != "" {
			if err := w.saveLocked(whitelistPath); err != nil {
				if hadPrev {
					w.Contacts[storeKey] = prev
				} else {
					delete(w.Contacts, storeKey)
				}
				w.mu.Unlock()
				return false, fmt.Sprintf("Failed to save permanent permission to whitelist: %v", err)
			}
		}
		w.mu.Unlock()
		return true, "Permission granted permanently (Always Allow Permission)."
	case "unsupported_os":
		return false, fmt.Sprintf("Interactive approval popup is only supported on Windows; preconfigure '%s' in whitelist.json on this platform.", displayName)
	default:
		return false, fmt.Sprintf("User denied '%s' permission for '%s'.", action, displayName)
	}
}

// GetExistingName returns the currently saved alias name across target and aliases, if any.
func (w *WhitelistConfig) GetExistingName(targets ...string) string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, t := range targets {
		if _, info := w.findContactLocked(t); info != nil && strings.TrimSpace(info.Name) != "" {
			return strings.TrimSpace(info.Name)
		}
	}
	return ""
}

// SnapshotKey returns the canonical whitelist key and existing permission state.
func (w *WhitelistConfig) SnapshotKey(key string) (string, ContactPermission, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	storeKey := canonicalKey(key)
	prev, exists := w.Contacts[storeKey]
	return storeKey, prev, exists
}

// RestoreKey rolls back a contact entry to a previous snapshot.
func (w *WhitelistConfig) RestoreKey(storeKey string, prev ContactPermission, existed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if existed {
		w.Contacts[storeKey] = prev
	} else {
		delete(w.Contacts, storeKey)
	}
}

// UpdateAndSave atomically updates a contact entry, propagates explicit revocations (false)
// across all matching alias keys, persists to disk, and rolls back on any save error.
func (w *WhitelistConfig) UpdateAndSave(key string, aliases []string, name string, allowRead, allowSend, allowSendFiles *bool, whitelistPath string) (ContactPermission, []string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	storeKey := canonicalKey(key)
	prevMap := make(map[string]ContactPermission, len(w.Contacts))
	for k, v := range w.Contacts {
		prevMap[k] = v
	}

	cur, exists := w.Contacts[storeKey]
	if !exists {
		cur = ContactPermission{Name: strings.TrimSpace(name)}
	} else if trimmed := strings.TrimSpace(name); trimmed != "" {
		cur.Name = trimmed
	}
	if allowRead != nil {
		cur.AlwaysAllowRead = *allowRead
	}
	if allowSend != nil {
		cur.AlwaysAllowSend = *allowSend
	}
	if allowSendFiles != nil {
		cur.AlwaysAllowSendFiles = *allowSendFiles
	}
	w.Contacts[storeKey] = cur

	// Propagate revocations (explicit false) across alternate alias keys (@s.whatsapp.net / @lid)
	var revokedAliases []string
	revoking := (allowRead != nil && !*allowRead) ||
		(allowSend != nil && !*allowSend) ||
		(allowSendFiles != nil && !*allowSendFiles)
	if revoking {
		allTargets := append([]string{key}, aliases...)
		for _, ak := range w.findMatchingKeysLocked(allTargets...) {
			if ak == storeKey {
				continue
			}
			entry := w.Contacts[ak]
			changed := false
			if allowRead != nil && !*allowRead && entry.AlwaysAllowRead {
				entry.AlwaysAllowRead = false
				changed = true
			}
			if allowSend != nil && !*allowSend && entry.AlwaysAllowSend {
				entry.AlwaysAllowSend = false
				changed = true
			}
			if allowSendFiles != nil && !*allowSendFiles && entry.AlwaysAllowSendFiles {
				entry.AlwaysAllowSendFiles = false
				changed = true
			}
			if changed {
				w.Contacts[ak] = entry
				revokedAliases = append(revokedAliases, ak)
			}
		}
	}

	if whitelistPath != "" {
		if err := w.saveLocked(whitelistPath); err != nil {
			w.Contacts = prevMap
			return ContactPermission{}, nil, err
		}
	}
	return cur, revokedAliases, nil
}

func (w *WhitelistConfig) UpdateContact(key, name string, allowRead, allowSend *bool) ContactPermission {
	cur, _, _ := w.UpdateAndSave(key, nil, name, allowRead, allowSend, nil, "")
	return cur
}

func truncateRunes(s string, maxRunes int) (string, bool) {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s, false
	}
	runes := []rune(s)
	return string(runes[:maxRunes]), true
}

func formatDisplayTarget(target string) string {
	trimmed := util.StripADDevice(target)
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "@s.whatsapp.net") {
		num := trimmed[:len(trimmed)-len("@s.whatsapp.net")]
		if num != "" {
			return "+" + num
		}
	}
	if isPhoneLike(trimmed) && !strings.HasPrefix(trimmed, "+") {
		return "+" + NormalizePhone(trimmed)
	}
	return trimmed
}

func powershellExePath() string {
	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		candidate := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "powershell"
}

func promptGuardrailPopup(action, name, target, preview string) string {
	if runtime.GOOS != "windows" {
		return "unsupported_os"
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_MCP_HEADLESS"))); v == "1" || v == "true" || v == "yes" {
		return "deny"
	}

	popupMu.Lock()
	defer popupMu.Unlock()

	cleanText := func(s string, maxRunes int) string {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
		s = util.SanitizeDisplayText(s)
		total := utf8.RuneCountInString(s)
		trimmed, cut := truncateRunes(s, maxRunes)
		if cut {
			trimmed = fmt.Sprintf("%s\n\n[Truncated: showing %d of %d chars]", trimmed, maxRunes, total)
		}
		return trimmed
	}

	badge := "READ CHAT"
	accentHex := "137,180,250" // Sky blue
	primaryLabel := "Allow Once"
	primaryDecision := "once"
	showAlways := true
	switch action {
	case "send_message":
		badge = "SEND MESSAGE"
		accentHex = "59,130,246"
		primaryLabel = "Send"
		switch {
		case strings.HasPrefix(preview, "[Voice Message]"):
			badge = "SEND VOICE NOTE"
		case strings.HasPrefix(preview, "[Poll ("):
			badge = "SEND POLL"
		case strings.HasPrefix(preview, "[Scheduled:"):
			badge = "SCHEDULE MESSAGE"
		case strings.HasPrefix(preview, "[Auto-Reply Listener"):
			badge = "AUTO-REPLY LISTENER"
		}
	case "send_document":
		badge = "SEND DOCUMENT"
		accentHex = "245,158,11" // Amber to highlight local file upload
		primaryLabel = "Send"
	case "write_file":
		badge = "CUSTOM SAVE PATH"
		accentHex = "245,158,11"
		primaryLabel = "Allow Once"
		showAlways = false
	case "update_whitelist":
		badge = "WHITELIST CHANGE"
		accentHex = "168,85,247"
		primaryLabel = "Approve"
		primaryDecision = "always"
		showAlways = false
	}

	cleanPreview := ""
	if preview != "" && action != "read_chat" {
		cleanPreview = cleanText(preview, 2000)
	}
	cleanName := strings.ReplaceAll(cleanText(name, 80), "\n", " ")
	cleanTarget := strings.ReplaceAll(cleanText(formatDisplayTarget(target), 80), "\n", " ")

	showAlwaysStr := "0"
	if showAlways {
		showAlwaysStr = "1"
	}

	psScript := buildPopupPowerShellScript()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, powershellExePath(), "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-ExecutionPolicy", "Bypass", "-Command", psScript)
	cmd.Env = append(os.Environ(),
		"WA_GUARD_BADGE="+badge,
		"WA_GUARD_ACCENT="+accentHex,
		"WA_GUARD_NAME="+cleanName,
		"WA_GUARD_TARGET="+cleanTarget,
		"WA_GUARD_PREVIEW="+cleanPreview,
		"WA_GUARD_PRIMARY_LABEL="+primaryLabel,
		"WA_GUARD_PRIMARY_DECISION="+primaryDecision,
		"WA_GUARD_SHOW_ALWAYS="+showAlwaysStr,
	)
	hideConsoleWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "deny"
	}
	res := strings.TrimSpace(strings.ToLower(string(out)))
	if res == "once" || res == "always" {
		return res
	}
	return "deny"
}

func buildPopupPowerShellScript() string {
	return `
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
try {
    Add-Type -Name WinNative -Namespace WaGuard -MemberDefinition '
        [DllImport("user32.dll")] public static extern bool SetProcessDPIAware();
        [DllImport("user32.dll")] public static extern bool ReleaseCapture();
        [DllImport("user32.dll")] public static extern int SendMessage(IntPtr hWnd, int Msg, int wParam, int lParam);
        [DllImport("dwmapi.dll")] public static extern int DwmSetWindowAttribute(IntPtr hwnd, int attr, ref int attrValue, int attrSize);
        [DllImport("uxtheme.dll", CharSet = CharSet.Unicode)] public static extern int SetWindowTheme(IntPtr hWnd, string pszSubAppName, string pszSubIdList);
    ' -ErrorAction Stop
    [void][WaGuard.WinNative]::SetProcessDPIAware()
} catch {}

$badge      = $env:WA_GUARD_BADGE
$name       = $env:WA_GUARD_NAME
$target     = $env:WA_GUARD_TARGET
$preview    = $env:WA_GUARD_PREVIEW
$pLabel     = $env:WA_GUARD_PRIMARY_LABEL
$pDec       = $env:WA_GUARD_PRIMARY_DECISION
$showAlways = ($env:WA_GUARD_SHOW_ALWAYS -eq '1')
$rgb        = ($env:WA_GUARD_ACCENT -split ',') | ForEach-Object { [int]$_ }
$accent     = [System.Drawing.Color]::FromArgb($rgb[0], $rgb[1], $rgb[2])

$hasPrev = -not [string]::IsNullOrEmpty($preview)
$W = 430
$H = if ($hasPrev) { 242 } else { 156 }

$bgPage   = [System.Drawing.Color]::FromArgb(19, 20, 29)
$bgCard   = [System.Drawing.Color]::FromArgb(29, 31, 44)
$bgInset  = [System.Drawing.Color]::FromArgb(13, 14, 21)
$border   = [System.Drawing.Color]::FromArgb(55, 59, 82)
$textPri  = [System.Drawing.Color]::FromArgb(241, 245, 249)
$textSub  = [System.Drawing.Color]::FromArgb(148, 163, 184)

$form = New-Object System.Windows.Forms.Form
$form.Text = 'WhatsApp Guardrail'
$form.Size = New-Object System.Drawing.Size($W, $H)
$form.StartPosition = 'CenterScreen'
$form.TopMost = $true
$form.FormBorderStyle = 'None'
$form.BackColor = $bgPage
$form.KeyPreview = $true
$form.ShowInTaskbar = $true

$form.Add_Paint({
    param($s, $e)
    $pen = New-Object System.Drawing.Pen($border, 1)
    $e.Graphics.DrawRectangle($pen, 0, 0, $s.Width - 1, $s.Height - 1)
    $pen.Dispose()
})

$form.Add_HandleCreated({
    try {
        $pref = 2
        [void][WaGuard.WinNative]::DwmSetWindowAttribute($form.Handle, 33, [ref]$pref, 4)
    } catch {}
})

$stripe = New-Object System.Windows.Forms.Panel
$stripe.BackColor = $accent
$stripe.Location = New-Object System.Drawing.Point(1, 1)
$stripe.Size = New-Object System.Drawing.Size(($W - 2), 3)
$form.Controls.Add($stripe)

$header = New-Object System.Windows.Forms.Panel
$header.BackColor = $bgPage
$header.Location = New-Object System.Drawing.Point(1, 4)
$header.Size = New-Object System.Drawing.Size(($W - 2), 28)
$dragHandler = {
    param($s, $e)
    if ($e.Button -eq [System.Windows.Forms.MouseButtons]::Left) {
        try {
            [void][WaGuard.WinNative]::ReleaseCapture()
            [void][WaGuard.WinNative]::SendMessage($form.Handle, 0xA1, 0x2, 0)
        } catch {}
    }
}
$header.Add_MouseDown($dragHandler)
$form.Controls.Add($header)

$dot = New-Object System.Windows.Forms.Panel
$dot.BackColor = $accent
$dot.Location = New-Object System.Drawing.Point(14, 11)
$dot.Size = New-Object System.Drawing.Size(7, 7)
$header.Controls.Add($dot)

$lblTitle = New-Object System.Windows.Forms.Label
$lblTitle.Text = 'WhatsApp Guardrail'
$lblTitle.Font = New-Object System.Drawing.Font('Segoe UI', 8.5, [System.Drawing.FontStyle]::Bold)
$lblTitle.ForeColor = $textPri
$lblTitle.Location = New-Object System.Drawing.Point(26, 6)
$lblTitle.AutoSize = $true
$lblTitle.Add_MouseDown($dragHandler)
$header.Controls.Add($lblTitle)

$script:secondsLeft = 45
$lblTimer = New-Object System.Windows.Forms.Label
$lblTimer.Text = '45s'
$lblTimer.Font = New-Object System.Drawing.Font('Segoe UI', 8)
$lblTimer.ForeColor = $textSub
$lblTimer.Location = New-Object System.Drawing.Point(($W - 64), 7)
$lblTimer.Size = New-Object System.Drawing.Size(30, 16)
$lblTimer.TextAlign = 'MiddleRight'
$header.Controls.Add($lblTimer)

$btnClose = New-Object System.Windows.Forms.Button
$btnClose.Text = [char]0x00D7
$btnClose.FlatStyle = 'Flat'
$btnClose.FlatAppearance.BorderSize = 0
$btnClose.FlatAppearance.MouseOverBackColor = [System.Drawing.Color]::FromArgb(220, 38, 38)
$btnClose.BackColor = $bgPage
$btnClose.ForeColor = $textSub
$btnClose.Font = New-Object System.Drawing.Font('Segoe UI', 10)
$btnClose.Location = New-Object System.Drawing.Point(($W - 30), 2)
$btnClose.Size = New-Object System.Drawing.Size(26, 24)
$btnClose.Cursor = [System.Windows.Forms.Cursors]::Hand
$btnClose.TabStop = $false
$btnClose.Add_Click({ $script:res = 'deny'; $form.Close() })
$header.Controls.Add($btnClose)

$cardW = $W - 28
$card = New-Object System.Windows.Forms.Panel
$card.BackColor = $bgCard
$card.Location = New-Object System.Drawing.Point(14, 38)
$card.Size = New-Object System.Drawing.Size($cardW, 52)
$card.Add_Paint({
    param($s, $e)
    $pen = New-Object System.Drawing.Pen($border, 1)
    $e.Graphics.DrawRectangle($pen, 0, 0, $s.Width - 1, $s.Height - 1)
    $pen.Dispose()
})
$form.Controls.Add($card)

$lblBadge = New-Object System.Windows.Forms.Label
$lblBadge.Text = $badge
$lblBadge.Font = New-Object System.Drawing.Font('Segoe UI', 6.75, [System.Drawing.FontStyle]::Bold)
$lblBadge.ForeColor = $accent
$lblBadge.Location = New-Object System.Drawing.Point(12, 7)
$lblBadge.AutoSize = $true
$card.Controls.Add($lblBadge)

$showSub = ($name -ne $target) -and -not [string]::IsNullOrEmpty($target)
$nameW = if ($showSub) { $cardW - 190 } else { $cardW - 24 }

$lblName = New-Object System.Windows.Forms.Label
$lblName.Text = $name
$lblName.Font = New-Object System.Drawing.Font('Segoe UI', 10.5, [System.Drawing.FontStyle]::Bold)
$lblName.ForeColor = $textPri
$lblName.Location = New-Object System.Drawing.Point(11, 22)
$lblName.Size = New-Object System.Drawing.Size($nameW, 22)
$lblName.TextAlign = 'MiddleLeft'
$lblName.AutoEllipsis = $true
$card.Controls.Add($lblName)

if ($showSub) {
    $lblSub = New-Object System.Windows.Forms.Label
    $lblSub.Text = $target
    $lblSub.Font = New-Object System.Drawing.Font('Consolas', 8.5)
    $lblSub.ForeColor = $textSub
    $lblSub.Location = New-Object System.Drawing.Point(($cardW - 176), 23)
    $lblSub.Size = New-Object System.Drawing.Size(164, 21)
    $lblSub.TextAlign = 'MiddleRight'
    $lblSub.AutoEllipsis = $true
    $card.Controls.Add($lblSub)
}

$btnY = 104
if ($hasPrev) {
    $prevBox = New-Object System.Windows.Forms.Panel
    $prevBox.BackColor = $bgInset
    $prevBox.Location = New-Object System.Drawing.Point(14, 98)
    $prevBox.Size = New-Object System.Drawing.Size($cardW, 80)
    $prevBox.Add_Paint({
        param($s, $e)
        $pen = New-Object System.Drawing.Pen($border, 1)
        $e.Graphics.DrawRectangle($pen, 0, 0, $s.Width - 1, $s.Height - 1)
        $pen.Dispose()
    })
    $form.Controls.Add($prevBox)

    $lineCount = ($preview.Split([char]10)).Count
    $needScroll = ($preview.Length -gt 155) -or ($lineCount -gt 3)

    $txtPrev = New-Object System.Windows.Forms.TextBox
    $txtPrev.Multiline = $true
    $txtPrev.ReadOnly = $true
    $txtPrev.BorderStyle = 'None'
    $txtPrev.ScrollBars = if ($needScroll) { 'Vertical' } else { 'None' }
    $txtPrev.WordWrap = $true
    $txtPrev.BackColor = $bgInset
    $txtPrev.ForeColor = [System.Drawing.Color]::FromArgb(226, 232, 240)
    $txtPrev.Font = New-Object System.Drawing.Font('Segoe UI', 9)
    $txtPrev.Location = New-Object System.Drawing.Point(10, 9)
    $txtPrev.Size = New-Object System.Drawing.Size(($W - 48), 62)
    $txtPrev.Text = $preview.Replace([string][char]10, [Environment]::NewLine)
    $txtPrev.TabStop = $false
    $txtPrev.Add_HandleCreated({
        try { [void][WaGuard.WinNative]::SetWindowTheme($txtPrev.Handle, 'DarkMode_Explorer', $null) } catch {}
    })
    $prevBox.Controls.Add($txtPrev)

    $btnY = 192
}

$barBg = New-Object System.Windows.Forms.Panel
$barBg.BackColor = [System.Drawing.Color]::FromArgb(35, 38, 54)
$barBg.Location = New-Object System.Drawing.Point(1, ($H - 3))
$barBg.Size = New-Object System.Drawing.Size(($W - 2), 2)
$form.Controls.Add($barBg)

$barFill = New-Object System.Windows.Forms.Panel
$barFill.BackColor = $accent
$barFill.Location = New-Object System.Drawing.Point(0, 0)
$barFill.Size = New-Object System.Drawing.Size(($W - 2), 2)
$barBg.Controls.Add($barFill)

function New-ActionButton($text, $x, $y, $w, $h, $bg, $hover) {
    $b = New-Object System.Windows.Forms.Button
    $b.Text = $text
    $b.Location = New-Object System.Drawing.Point($x, $y)
    $b.Size = New-Object System.Drawing.Size($w, $h)
    $b.FlatStyle = 'Flat'
    $b.FlatAppearance.BorderSize = 0
    $b.FlatAppearance.MouseOverBackColor = $hover
    $b.BackColor = $bg
    $b.ForeColor = [System.Drawing.Color]::White
    $b.Font = New-Object System.Drawing.Font('Segoe UI', 8.5, [System.Drawing.FontStyle]::Bold)
    $b.Cursor = [System.Windows.Forms.Cursors]::Hand
    $b.UseVisualStyleBackColor = $false
    return $b
}

$script:res = 'deny'
$blueBg     = [System.Drawing.Color]::FromArgb(37, 99, 235)
$blueHov    = [System.Drawing.Color]::FromArgb(59, 130, 246)
$greenBg    = [System.Drawing.Color]::FromArgb(5, 150, 105)
$greenHov   = [System.Drawing.Color]::FromArgb(16, 185, 129)
$redBg      = [System.Drawing.Color]::FromArgb(220, 38, 38)
$redHov     = [System.Drawing.Color]::FromArgb(239, 68, 68)

if ($showAlways) {
    $btnPrimary = New-ActionButton $pLabel 14 $btnY 94 34 $blueBg $blueHov
    $btnPrimary.Add_Click({ $script:res = $pDec; $form.Close() })
    $form.Controls.Add($btnPrimary)

    $btnAlways = New-ActionButton 'Always Allow Permission' 116 $btnY 192 34 $greenBg $greenHov
    $btnAlways.Add_Click({ $script:res = 'always'; $form.Close() })
    $form.Controls.Add($btnAlways)

    $btnDeny = New-ActionButton 'Denied' 316 $btnY 100 34 $redBg $redHov
    $btnDeny.Add_Click({ $script:res = 'deny'; $form.Close() })
    $form.Controls.Add($btnDeny)
} else {
    $btnPrimary = New-ActionButton $pLabel 14 $btnY 194 34 $greenBg $greenHov
    $btnPrimary.Add_Click({ $script:res = $pDec; $form.Close() })
    $form.Controls.Add($btnPrimary)

    $btnDeny = New-ActionButton 'Denied' 222 $btnY 194 34 $redBg $redHov
    $btnDeny.Add_Click({ $script:res = 'deny'; $form.Close() })
    $form.Controls.Add($btnDeny)
}

$form.Add_KeyDown({
    param($s, $e)
    if ($e.KeyCode -eq [System.Windows.Forms.Keys]::Escape) {
        $script:res = 'deny'
        $form.Close()
    }
})

$timer = New-Object System.Windows.Forms.Timer
$timer.Interval = 1000
$timer.Add_Tick({
    $script:secondsLeft--
    if ($script:secondsLeft -le 0) {
        $timer.Stop()
        $script:res = 'deny'
        $form.Close()
    } else {
        $lblTimer.Text = "$($script:secondsLeft)s"
        $barFill.Width = [Math]::Max(0, [int](($W - 2) * ($script:secondsLeft / 45.0)))
    }
})
$form.Add_Shown({
    $form.ActiveControl = $lblTitle
    $form.Activate()
    $timer.Start()
})
$form.Add_FormClosed({ $timer.Stop(); $timer.Dispose() })

[void]$form.ShowDialog()
Write-Output $script:res
`
}
