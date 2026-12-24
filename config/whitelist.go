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

var nonDigitsRegex = regexp.MustCompile(`\D`)

func NormalizePhone(phone string) string {
	clean := nonDigitsRegex.ReplaceAllString(phone, "")
	if len(clean) == 10 {
		clean = "91" + clean
	}
	return clean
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
	if err := os.WriteFile(tmpFile, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmpFile, path)
}

func isGroupJID(target string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(target)), "@g.us")
}

func (w *WhitelistConfig) findContactLocked(target string) (string, *ContactPermission) {
	cleanTarget := NormalizePhone(target)
	lowerTarget := strings.ToLower(strings.TrimSpace(target))

	for key, info := range w.Contacts {
		if strings.EqualFold(key, strings.TrimSpace(target)) ||
			(cleanTarget != "" && len(cleanTarget) >= 10 && key == cleanTarget) ||
			(lowerTarget != "" && strings.EqualFold(info.Name, lowerTarget)) {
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

// CheckPermission enforces strict guardrails for read_chat and send_message.
// - Group reads are allowed if AllowAllGroupsRead is true.
// - Private 1-on-1 reads and all sends require AlwaysAllow* or interactive user approval.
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
	decision := promptGuardrailPopup(action, displayName, target, preview)
	switch decision {
	case "once":
		return true, "Permission granted for this request only (Allow Once)."
	case "always":
		storeKey := matchedKey
		if storeKey == "" {
			if isGroup {
				storeKey = strings.TrimSpace(target)
			} else if d := NormalizePhone(target); len(d) >= 10 {
				storeKey = d
			} else {
				storeKey = strings.TrimSpace(target)
			}
		}
		var allowRead, allowSend *bool
		t := true
		if action == "read_chat" {
			allowRead = &t
		} else if action == "send_message" {
			allowSend = &t
		}
		w.UpdateContact(storeKey, displayName, allowRead, allowSend)
		if whitelistPath != "" {
			_ = w.Save(whitelistPath)
		}
		return true, "Permission granted permanently (Always Allow)."
	default:
		return false, fmt.Sprintf("User denied '%s' permission for '%s'.", action, displayName)
	}
}

func (w *WhitelistConfig) UpdateContact(key, name string, allowRead, allowSend *bool) ContactPermission {
	w.mu.Lock()
	defer w.mu.Unlock()

	storeKey := strings.TrimSpace(key)
	if !isGroupJID(storeKey) {
		if cleanPhone := NormalizePhone(storeKey); len(cleanPhone) >= 10 {
			storeKey = cleanPhone
		}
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

func promptGuardrailPopup(action, name, target, preview string) string {
	if runtime.GOOS != "windows" {
		return "deny"
	}

	escapePS := func(s string) string {
		s = strings.ReplaceAll(s, "'", "''")
		s = strings.ReplaceAll(s, "\r", " ")
		s = strings.ReplaceAll(s, "\n", " ")
		if len(s) > 300 {
			s = s[:297] + "..."
		}
		return s
	}

	actionDesc := "READ private 1-on-1 messages from:"
	if action == "send_message" {
		actionDesc = "SEND a WhatsApp message to:"
	}

	previewBlock := ""
	if action == "send_message" && preview != "" {
		previewBlock = fmt.Sprintf(`
$lblPrev = New-Object System.Windows.Forms.Label
$lblPrev.Text = 'Message Preview:'
$lblPrev.ForeColor = [System.Drawing.Color]::FromArgb(186,194,222)
$lblPrev.Location = New-Object System.Drawing.Point(20,95)
$lblPrev.AutoSize = $true
$form.Controls.Add($lblPrev)

$txtPrev = New-Object System.Windows.Forms.TextBox
$txtPrev.Multiline = $true
$txtPrev.ReadOnly = $true
$txtPrev.Text = '%s'
$txtPrev.BackColor = [System.Drawing.Color]::FromArgb(17,17,27)
$txtPrev.ForeColor = [System.Drawing.Color]::FromArgb(245,224,220)
$txtPrev.Location = New-Object System.Drawing.Point(20,118)
$txtPrev.Size = New-Object System.Drawing.Size(420,75)
$form.Controls.Add($txtPrev)
`, escapePS(preview))
	}

	psScript := fmt.Sprintf(`
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$form = New-Object System.Windows.Forms.Form
$form.Text = 'WhatsApp AI Guardrail Authorization'
$form.Size = New-Object System.Drawing.Size(480,275)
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
$lblAct.AutoSize = $true
$form.Controls.Add($lblAct)

$lblTarget = New-Object System.Windows.Forms.Label
$lblTarget.Text = '%s (%s)'
$lblTarget.ForeColor = [System.Drawing.Color]::FromArgb(166,227,161)
$lblTarget.Font = New-Object System.Drawing.Font('Segoe UI',11,[System.Drawing.FontStyle]::Bold)
$lblTarget.Location = New-Object System.Drawing.Point(20,46)
$lblTarget.AutoSize = $true
$form.Controls.Add($lblTarget)
%s
$script:res = 'deny'
$btnOnce = New-Object System.Windows.Forms.Button
$btnOnce.Text = 'Allow Once'
$btnOnce.BackColor = [System.Drawing.Color]::FromArgb(137,180,250)
$btnOnce.Location = New-Object System.Drawing.Point(20,200)
$btnOnce.Size = New-Object System.Drawing.Size(110,32)
$btnOnce.Add_Click({ $script:res = 'once'; $form.Close() })
$form.Controls.Add($btnOnce)

$btnAlways = New-Object System.Windows.Forms.Button
$btnAlways.Text = 'Always Allow'
$btnAlways.BackColor = [System.Drawing.Color]::FromArgb(166,227,161)
$btnAlways.Location = New-Object System.Drawing.Point(145,200)
$btnAlways.Size = New-Object System.Drawing.Size(120,32)
$btnAlways.Add_Click({ $script:res = 'always'; $form.Close() })
$form.Controls.Add($btnAlways)

$btnDeny = New-Object System.Windows.Forms.Button
$btnDeny.Text = 'Deny'
$btnDeny.BackColor = [System.Drawing.Color]::FromArgb(243,139,168)
$btnDeny.Location = New-Object System.Drawing.Point(340,200)
$btnDeny.Size = New-Object System.Drawing.Size(100,32)
$btnDeny.Add_Click({ $script:res = 'deny'; $form.Close() })
$form.Controls.Add($btnDeny)

[void]$form.ShowDialog()
Write-Output $script:res
`, escapePS(actionDesc), escapePS(name), escapePS(target), previewBlock)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", psScript)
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
