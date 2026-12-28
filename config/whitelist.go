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
	lowerTarget := strings.ToLower(trimmed)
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
		if strings.EqualFold(key, trimmed) ||
			(cleanTarget != "" && len(cleanTarget) >= 10 && key == cleanTarget) ||
			(lowerTarget != "" && info.Name != "" && strings.EqualFold(info.Name, lowerTarget)) {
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
	w.mu.RLock()
	isGroup := isGroupJID(target)

	if action == "read_chat" && isGroup && w.AllowAllGroupsRead {
		w.mu.RUnlock()
		return true, "Group reading is unconditionally allowed."
	}

	matchedKey, contactInfo := w.findContactLocked(target)
	displayName := target
	if contactInfo != nil {
		if contactInfo.Name != "" {
			displayName = contactInfo.Name
		}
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

	// Not pre-approved: prompt user via Windows Guardrail popup (Allow Once / Always Allow / Deny)
	decision := PromptFunc(action, displayName, target, preview)
	switch decision {
	case "once":
		return true, "Permission granted for this request only (Allow Once)."
	case "always":
		if action == "update_whitelist" {
			return true, "Whitelist permission change approved by user."
		}
		storeKey := matchedKey
		if storeKey == "" {
			if isSpecialJID(target) || isLIDJID(target) {
				storeKey = strings.TrimSpace(target)
			} else if isPhoneLike(target) {
				storeKey = NormalizePhone(target)
			} else {
				storeKey = strings.TrimSpace(target)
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
		return true, "Permission granted permanently (Always Allow)."
	case "unsupported_os":
		return false, fmt.Sprintf("Interactive approval popup is only supported on Windows; preconfigure '%s' in whitelist.json on this platform.", displayName)
	default:
		return false, fmt.Sprintf("User denied '%s' permission for '%s'.", action, displayName)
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

func promptGuardrailPopup(action, name, target, preview string) string {
	if runtime.GOOS != "windows" {
		return "unsupported_os"
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_MCP_HEADLESS"))); v == "1" || v == "true" || v == "yes" {
		return "deny"
	}

	popupMu.Lock()
	defer popupMu.Unlock()

	escapePS := func(s string, maxRunes int) string {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
		total := utf8.RuneCountInString(s)
		trimmed, cut := truncateRunes(s, maxRunes)
		if cut {
			trimmed = fmt.Sprintf("%s\n\n[TRUNCATED: showing %d of %d chars]", trimmed, maxRunes, total)
		}
		trimmed = strings.ReplaceAll(trimmed, "'", "''")
		return trimmed
	}

	actionDesc := "READ private 1-on-1 messages from:"
	if action == "send_message" {
		actionDesc = "SEND a WhatsApp message to:"
	} else if action == "update_whitelist" {
		actionDesc = "GRANT permanent AI whitelist permissions for:"
	}

	formHeight := 165
	btnY := 95
	previewBlock := ""
	if preview != "" && (action == "send_message" || action == "update_whitelist") {
		formHeight = 315
		btnY = 235
		previewLabel := "Message Preview:"
		if action == "update_whitelist" {
			previewLabel = "Requested Permission Change:"
		}
		// Keep single-quoted PowerShell literal safe by joining newlines outside quotes
		psPreview := strings.ReplaceAll(escapePS(preview, 2000), "\n", "' + [Environment]::NewLine + '")
		previewBlock = fmt.Sprintf(`
$lblPrev = New-Object System.Windows.Forms.Label
$lblPrev.Text = '%s'
$lblPrev.ForeColor = [System.Drawing.Color]::FromArgb(186,194,222)
$lblPrev.Location = New-Object System.Drawing.Point(20,96)
$lblPrev.AutoSize = $true
$form.Controls.Add($lblPrev)

$txtPrev = New-Object System.Windows.Forms.TextBox
$txtPrev.Multiline = $true
$txtPrev.ReadOnly = $true
$txtPrev.ScrollBars = 'Vertical'
$txtPrev.WordWrap = $true
$txtPrev.Text = '%s'
$txtPrev.BackColor = [System.Drawing.Color]::FromArgb(17,17,27)
$txtPrev.ForeColor = [System.Drawing.Color]::FromArgb(245,224,220)
$txtPrev.Location = New-Object System.Drawing.Point(20,118)
$txtPrev.Size = New-Object System.Drawing.Size(440,105)
$form.Controls.Add($txtPrev)
`, previewLabel, psPreview)
	}

	allowButtons := fmt.Sprintf(`
$btnOnce = New-Object System.Windows.Forms.Button
$btnOnce.Text = 'Allow Once'
$btnOnce.BackColor = [System.Drawing.Color]::FromArgb(137,180,250)
$btnOnce.Location = New-Object System.Drawing.Point(20,%d)
$btnOnce.Size = New-Object System.Drawing.Size(110,32)
$btnOnce.Add_Click({ $script:res = 'once'; $form.Close() })
$form.Controls.Add($btnOnce)

$btnAlways = New-Object System.Windows.Forms.Button
$btnAlways.Text = 'Always Allow'
$btnAlways.BackColor = [System.Drawing.Color]::FromArgb(166,227,161)
$btnAlways.Location = New-Object System.Drawing.Point(145,%d)
$btnAlways.Size = New-Object System.Drawing.Size(120,32)
$btnAlways.Add_Click({ $script:res = 'always'; $form.Close() })
$form.Controls.Add($btnAlways)
`, btnY, btnY)
	if action == "update_whitelist" {
		allowButtons = fmt.Sprintf(`
$btnAlways = New-Object System.Windows.Forms.Button
$btnAlways.Text = 'Approve Change'
$btnAlways.BackColor = [System.Drawing.Color]::FromArgb(166,227,161)
$btnAlways.Location = New-Object System.Drawing.Point(20,%d)
$btnAlways.Size = New-Object System.Drawing.Size(140,32)
$btnAlways.Add_Click({ $script:res = 'always'; $form.Close() })
$form.Controls.Add($btnAlways)
`, btnY)
	}

	safeName := strings.ReplaceAll(escapePS(name, 120), "\n", " ")
	safeTarget := strings.ReplaceAll(escapePS(target, 120), "\n", " ")

	psScript := fmt.Sprintf(`
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$form = New-Object System.Windows.Forms.Form
$form.Text = 'WhatsApp AI Guardrail Authorization'
$form.Size = New-Object System.Drawing.Size(500,%d)
$form.StartPosition = 'CenterScreen'
$form.TopMost = $true
$form.FormBorderStyle = 'FixedDialog'
$form.MaximizeBox = $false
$form.MinimizeBox = $false
$form.BackColor = [System.Drawing.Color]::FromArgb(30,30,46)

$lblAct = New-Object System.Windows.Forms.Label
$lblAct.Text = '%s'
$lblAct.ForeColor = [System.Drawing.Color]::FromArgb(205,214,244)
$lblAct.Font = New-Object System.Drawing.Font('Segoe UI',10)
$lblAct.Location = New-Object System.Drawing.Point(20,18)
$lblAct.Size = New-Object System.Drawing.Size(440,24)
$form.Controls.Add($lblAct)

$lblTarget = New-Object System.Windows.Forms.Label
$lblTarget.Text = '%s (%s)'
$lblTarget.ForeColor = [System.Drawing.Color]::FromArgb(166,227,161)
$lblTarget.Font = New-Object System.Drawing.Font('Segoe UI',10,[System.Drawing.FontStyle]::Bold)
$lblTarget.Location = New-Object System.Drawing.Point(20,46)
$lblTarget.Size = New-Object System.Drawing.Size(440,42)
$form.Controls.Add($lblTarget)
%s
$script:res = 'deny'
%s
$btnDeny = New-Object System.Windows.Forms.Button
$btnDeny.Text = 'Deny'
$btnDeny.BackColor = [System.Drawing.Color]::FromArgb(243,139,168)
$btnDeny.Location = New-Object System.Drawing.Point(360,%d)
$btnDeny.Size = New-Object System.Drawing.Size(100,32)
$btnDeny.Add_Click({ $script:res = 'deny'; $form.Close() })
$form.Controls.Add($btnDeny)

[void]$form.ShowDialog()
Write-Output $script:res
`, formHeight, escapePS(actionDesc, 100), safeName, safeTarget, previewBlock, allowButtons, btnY)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-ExecutionPolicy", "Bypass", "-Command", psScript)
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
