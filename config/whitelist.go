package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type ContactPermission struct {
	Name            string `json:"name"`
	AlwaysAllowRead bool   `json:"always_allow_read"`
	AlwaysAllowSend bool   `json:"always_allow_send"`
}

type WhitelistConfig struct {
	AllowAllGroupsRead bool                         `json:"allow_all_groups_read"`
	Contacts           map[string]ContactPermission `json:"contacts"`
	mu                 sync.RWMutex
}

var (
	nonDigitsRegex = regexp.MustCompile(`\D`)
	popupMu        sync.Mutex
)

// NormalizePhone strips non-digits and prepends a default country code to 10-digit local numbers.
// Set WHATSAPP_DEFAULT_COUNTRY_CODE="" to disable automatic prefixing, or e.g. "1" / "44" / "91".
func NormalizePhone(phone string) string {
	clean := nonDigitsRegex.ReplaceAllString(phone, "")
	if len(clean) == 10 {
		cc := "91"
		if envCC, ok := os.LookupEnv("WHATSAPP_DEFAULT_COUNTRY_CODE"); ok {
			cc = nonDigitsRegex.ReplaceAllString(envCC, "")
		}
		if cc != "" {
			clean = cc + clean
		}
	}
	return clean
}

func isSpecialJID(target string) bool {
	lower := strings.ToLower(strings.TrimSpace(target))
	return strings.HasSuffix(lower, "@g.us") ||
		strings.HasSuffix(lower, "@newsletter") ||
		lower == "status@broadcast" ||
		strings.HasSuffix(lower, "@broadcast")
}

func isGroupJID(target string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(target)), "@g.us")
}

func isLIDJID(target string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(target)), "@lid")
}

func isPhoneLike(target string) bool {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || isSpecialJID(trimmed) || isLIDJID(trimmed) {
		return false
	}
	// Strip optional @s.whatsapp.net suffix
	if idx := strings.Index(strings.ToLower(trimmed), "@s.whatsapp.net"); idx != -1 {
		trimmed = trimmed[:idx]
	} else if strings.Contains(trimmed, "@") {
		return false
	}
	// Require every character to be a digit or common phone punctuation
	for _, r := range trimmed {
		if (r < '0' || r > '9') && r != '+' && r != '-' && r != ' ' && r != '(' && r != ')' {
			return false
		}
	}
	return len(nonDigitsRegex.ReplaceAllString(trimmed, "")) >= 7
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

	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("error parsing whitelist json: %w", err)
	}

	if cfg.Contacts == nil {
		cfg.Contacts = make(map[string]ContactPermission)
	}
	return cfg, nil
}

func (w *WhitelistConfig) Save(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	data, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}

	tmpFile := path + ".tmp"
	if err := os.WriteFile(tmpFile, data, 0600); err != nil {
		return err
	}

	var renameErr error
	for attempt := 0; attempt < 3; attempt++ {
		if renameErr = os.Rename(tmpFile, path); renameErr == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = os.Remove(tmpFile)
	return renameErr
}

func (w *WhitelistConfig) findContactLocked(target string) (string, *ContactPermission) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return "", nil
	}
	lowerTarget := strings.ToLower(trimmed)
	isJID := strings.Contains(trimmed, "@")
	cleanTarget := ""
	if isPhoneLike(trimmed) {
		cleanTarget = NormalizePhone(trimmed)
	}

	// Exact key / normalized phone match first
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
			(cleanTarget != "" && len(cleanTarget) >= 10 && key == cleanTarget) ||
			(!isJID && lowerTarget != "" && info.Name != "" && strings.EqualFold(info.Name, lowerTarget)) {
			infCopy := info
			return key, &infCopy
		}
	}
	return "", nil
}

// IsReadAllowed checks without prompting whether reading a chat is pre-approved.
// Used to filter search_messages, get_unread_messages, and list_recent_chats safely.
func (w *WhitelistConfig) IsReadAllowed(target string) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()

	if isGroupJID(target) {
		return w.AllowAllGroupsRead
	}

	_, info := w.findContactLocked(target)
	return info != nil && info.AlwaysAllowRead
}

// PromptFunc can be overridden in tests to avoid spawning a desktop dialog.
var PromptFunc = promptGuardrailPopup

// CheckPermission enforces strict guardrails for read_chat, send_message, and update_whitelist.
// - Group reads are allowed if AllowAllGroupsRead is true.
// - Private 1-on-1 reads and all sends require AlwaysAllow* or interactive user approval.
// - update_whitelist always requires interactive user approval (cannot self-grant).
func (w *WhitelistConfig) CheckPermission(action string, target string, preview string, whitelistPath string) (bool, string) {
	return w.CheckPermissionWithDisplayName(action, target, "", preview, whitelistPath)
}

// CheckPermissionWithDisplayName is identical to CheckPermission but displays a resolved
// human-readable contact/group name in the approval popup even for unlisted contacts.
func (w *WhitelistConfig) CheckPermissionWithDisplayName(action string, target string, displayHint string, preview string, whitelistPath string) (bool, string) {
	trimmedTarget := strings.TrimSpace(target)
	if trimmedTarget == "" {
		return false, "Empty target denied by guardrail."
	}

	w.mu.RLock()
	isGroup := isGroupJID(trimmedTarget)

	if action == "read_chat" && isGroup && w.AllowAllGroupsRead {
		w.mu.RUnlock()
		return true, "Group reading is unconditionally allowed."
	}

	matchedKey, contactInfo := w.findContactLocked(trimmedTarget)
	displayName := strings.TrimSpace(displayHint)
	if contactInfo != nil && strings.TrimSpace(contactInfo.Name) != "" {
		displayName = strings.TrimSpace(contactInfo.Name)
	}
	if displayName == "" {
		displayName = trimmedTarget
	}
	if contactInfo != nil {
		if action == "read_chat" && contactInfo.AlwaysAllowRead {
			w.mu.RUnlock()
			return true, fmt.Sprintf("Always allowed reading for %s.", displayName)
		}
		if action == "send_message" && contactInfo.AlwaysAllowSend {
			w.mu.RUnlock()
			return true, fmt.Sprintf("Always allowed sending to %s.", displayName)
		}
	}
	w.mu.RUnlock()

	// Not pre-approved: prompt user via Windows Guardrail popup
	decision := PromptFunc(action, displayName, trimmedTarget, preview)
	switch decision {
	case "once":
		return true, "Permission granted for this request only."
	case "always":
		if action == "update_whitelist" {
			return true, "Whitelist permission change approved by user."
		}
		storeKey := matchedKey
		if storeKey == "" {
			if isSpecialJID(trimmedTarget) || isLIDJID(trimmedTarget) {
				storeKey = trimmedTarget
			} else if isPhoneLike(trimmedTarget) {
				storeKey = NormalizePhone(trimmedTarget)
			} else {
				storeKey = trimmedTarget
			}
		}

		// Snapshot previous state so we can roll back if persisting to disk fails
		w.mu.RLock()
		prev, hadPrev := w.Contacts[storeKey]
		w.mu.RUnlock()

		var allowRead, allowSend *bool
		t := true
		if action == "read_chat" {
			allowRead = &t
		} else if action == "send_message" {
			allowSend = &t
		}
		w.UpdateContact(storeKey, displayName, allowRead, allowSend)
		if whitelistPath != "" {
			if err := w.Save(whitelistPath); err != nil {
				w.mu.Lock()
				if hadPrev {
					w.Contacts[storeKey] = prev
				} else {
					delete(w.Contacts, storeKey)
				}
				w.mu.Unlock()
				return false, fmt.Sprintf("Failed to save permanent permission to whitelist: %v", err)
			}
		}
		return true, "Permission granted permanently (Always Allow Permission)."
	case "unsupported_os":
		return false, fmt.Sprintf("Interactive approval popup is only supported on Windows; preconfigure '%s' in whitelist.json on this platform.", displayName)
	default:
		return false, fmt.Sprintf("User denied '%s' permission for '%s'.", action, displayName)
	}
}

// SnapshotKey returns the canonical whitelist key and existing permission state (for rollback).
func (w *WhitelistConfig) SnapshotKey(key string) (string, ContactPermission, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	storeKey := strings.TrimSpace(key)
	if isPhoneLike(storeKey) {
		storeKey = NormalizePhone(storeKey)
	}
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

func (w *WhitelistConfig) UpdateContact(key, name string, allowRead, allowSend *bool) ContactPermission {
	w.mu.Lock()
	defer w.mu.Unlock()

	storeKey := strings.TrimSpace(key)
	if isPhoneLike(storeKey) {
		storeKey = NormalizePhone(storeKey)
	}

	cur, exists := w.Contacts[storeKey]
	if !exists {
		cur = ContactPermission{
			Name:            name,
			AlwaysAllowRead: false,
			AlwaysAllowSend: false,
		}
	}

	if name != "" {
		cur.Name = name
	}
	if allowRead != nil {
		cur.AlwaysAllowRead = *allowRead
	}
	if allowSend != nil {
		cur.AlwaysAllowSend = *allowSend
	}

	w.Contacts[storeKey] = cur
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
	trimmed := strings.TrimSpace(target)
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
	if action == "send_message" {
		badge = "SEND MESSAGE"
		accentHex = "59,130,246" // Crisp royal blue
		primaryLabel = "Send"
		primaryDecision = "once"
		if strings.HasPrefix(preview, "[Document:") {
			badge = "SEND DOCUMENT"
		} else if strings.HasPrefix(preview, "[Voice Message]") {
			badge = "SEND VOICE NOTE"
		}
	} else if action == "update_whitelist" {
		badge = "WHITELIST CHANGE"
		accentHex = "168,85,247" // Soft purple
		primaryLabel = "Approve"
		primaryDecision = "always"
		showAlways = false
	}

	cleanPreview := ""
	if preview != "" && (action == "send_message" || action == "update_whitelist") {
		cleanPreview = cleanText(preview, 2000)
	}
	cleanName := strings.ReplaceAll(cleanText(name, 80), "\n", " ")
	cleanTarget := strings.ReplaceAll(cleanText(formatDisplayTarget(target), 80), "\n", " ")

	showAlwaysStr := "0"
	if showAlways {
		showAlwaysStr = "1"
	}

	// All dynamic values are passed via environment variables, never interpolated into PowerShell code.
	psScript := buildPopupPowerShellScript()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-ExecutionPolicy", "Bypass", "-Command", psScript)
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

# Subtle outer border
$form.Add_Paint({
    param($s, $e)
    $pen = New-Object System.Drawing.Pen($border, 1)
    $e.Graphics.DrawRectangle($pen, 0, 0, $s.Width - 1, $s.Height - 1)
    $pen.Dispose()
})

# Rounded corners on Windows 11
$form.Add_HandleCreated({
    try {
        $pref = 2
        [void][WaGuard.WinNative]::DwmSetWindowAttribute($form.Handle, 33, [ref]$pref, 4)
    } catch {}
})

# Top accent stripe
$stripe = New-Object System.Windows.Forms.Panel
$stripe.BackColor = $accent
$stripe.Location = New-Object System.Drawing.Point(1, 1)
$stripe.Size = New-Object System.Drawing.Size(($W - 2), 3)
$form.Controls.Add($stripe)

# Header bar (draggable)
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

# Contact card (compact: name on left, phone/JID right-aligned on same row)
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

# Message preview (when applicable)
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

# Countdown hairline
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

# Security: Escape denies; Enter never accidentally sends or approves.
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
    if ($env:WA_GUARD_SCREENSHOT) {
        Start-Sleep -Milliseconds 150
        $bmp = New-Object System.Drawing.Bitmap($form.Width, $form.Height)
        $form.DrawToBitmap($bmp, (New-Object System.Drawing.Rectangle(0, 0, $form.Width, $form.Height)))
        $bmp.Save($env:WA_GUARD_SCREENSHOT, [System.Drawing.Imaging.ImageFormat]::Png)
        $bmp.Dispose()
        $script:res = 'deny'
        $form.Close()
        return
    }
    $timer.Start()
})
$form.Add_FormClosed({ $timer.Stop(); $timer.Dispose() })

[void]$form.ShowDialog()
Write-Output $script:res
`
}
