package backup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"time"

	"github.com/yeka/zip"
	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/secret"
)

const cloudflareType = "cloudflare"

type ProviderSummary struct {
	Type        string `json:"type"`
	Accounts    int    `json:"accounts"`
	Credentials int    `json:"credentials"`
	SSHKeys     int    `json:"ssh_keys"`
}

func (t Table) column(name string) int {
	return slices.Index(t.Columns, name)
}

func cell(row []any, index int) any {
	if index < 0 || index >= len(row) {
		return nil
	}
	return row[index]
}

func hasSecret(v any) bool {
	switch x := v.(type) {
	case map[string]string:
		return x[secretTag] != ""
	case map[string]any:
		s, _ := x[secretTag].(string)
		return s != ""
	case string:
		return x != ""
	default:
		return false
	}
}

func (f *File) providerSummary() []ProviderSummary {
	groups := map[string]ProviderSummary{}
	accountTypes := map[string]string{}
	accounts := f.Tables["provider_accounts"]
	idCol, typeCol, credsCol := accounts.column("id"), accounts.column("type"), accounts.column("credentials")
	for _, row := range accounts.Rows {
		typ, _ := cell(row, typeCol).(string)
		if typ == "" {
			continue
		}
		group := groups[typ]
		group.Type = typ
		group.Accounts++
		if hasSecret(cell(row, credsCol)) {
			group.Credentials++
		}
		groups[typ] = group
		accountTypes[fmt.Sprint(cell(row, idCol))] = typ
	}
	servers := f.Tables["servers"]
	accountCol, keyCol := servers.column("provider_account_id"), servers.column("ssh_private_key")
	for _, row := range servers.Rows {
		typ := accountTypes[fmt.Sprint(cell(row, accountCol))]
		if typ != "" && hasSecret(cell(row, keyCol)) {
			group := groups[typ]
			group.SSHKeys++
			groups[typ] = group
		}
	}
	if cf := f.Tables["cloudflare_accounts"]; len(cf.Rows) != 0 {
		group := ProviderSummary{Type: cloudflareType, Accounts: len(cf.Rows)}
		col := cf.column("token")
		for _, row := range cf.Rows {
			if hasSecret(cell(row, col)) {
				group.Credentials++
			}
		}
		groups[cloudflareType] = group
	}
	out := make([]ProviderSummary, 0, len(groups))
	for _, group := range groups {
		out = append(out, group)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out
}

type CredentialGroup struct {
	Type     string `json:"type"`
	Accounts int64  `json:"accounts"`
}

// CredentialGroups lists available groups without reading any secrets.
func CredentialGroups(db *gorm.DB) ([]CredentialGroup, error) {
	groups := []CredentialGroup{}
	if err := db.Model(&models.ProviderAccount{}).Select("type, count(*) as accounts").
		Group("type").Order("type").Scan(&groups).Error; err != nil {
		return nil, err
	}
	var cf int64
	if err := db.Model(&models.CloudflareAccount{}).Count(&cf).Error; err != nil {
		return nil, err
	}
	if cf > 0 {
		groups = append(groups, CredentialGroup{Type: cloudflareType, Accounts: cf})
	}
	return groups, nil
}

type credentialAccount struct {
	models.ProviderAccount
	Credentials             json.RawMessage                `json:"credentials"`
	LightsailNetworkProfile models.LightsailNetworkProfile `json:"lightsail_network_profile"`
}

type credentialCloudflare struct {
	models.CloudflareAccount
	Token string `json:"token"`
}

type credentialSSH struct {
	ID                uint          `json:"id"`
	ProviderAccountID uint          `json:"provider_account_id"`
	Name              string        `json:"name"`
	ProviderRef       string        `json:"provider_ref"`
	Region            string        `json:"region"`
	SSHUser           string        `json:"ssh_user"`
	SSHPrivateKey     secret.String `json:"ssh_private_key"`
}

type credentialArchiveEntry struct {
	Format   int             `json:"format"`
	Type     string          `json:"type"`
	Accounts any             `json:"accounts"`
	SSHKeys  []credentialSSH `json:"ssh_keys,omitempty"`
}

var ErrNoCredentialGroups = errors.New("برای خروجی ZIP حداقل یک ارائه‌دهنده با حساب ذخیره‌شده انتخاب کنید")

// ExportCredentials writes one JSON entry per selected provider type. The
// full panel backup remains the format for restoring accounts and their links.
func ExportCredentials(db *gorm.DB, types []string, password string) ([]byte, error) {
	var entries []credentialArchiveEntry
	err := db.Transaction(func(tx *gorm.DB) error {
		groups, err := CredentialGroups(tx)
		if err != nil {
			return err
		}
		available := map[string]bool{}
		for _, group := range groups {
			available[group.Type] = true
		}
		if len(types) == 0 {
			for _, group := range groups {
				types = append(types, group.Type)
			}
		}
		if len(types) == 0 {
			return ErrNoCredentialGroups
		}
		for _, typ := range types {
			if !available[typ] {
				return ErrNoCredentialGroups
			}
			available[typ] = false
			entry, err := exportCredentialGroup(tx, typ)
			if err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range entries {
		name := url.PathEscape(entry.Type) + ".json"
		var file io.Writer
		if password == "" {
			file, err = writer.Create(name)
		} else {
			file, err = writer.Encrypt(name, password, zip.AES256Encryption)
		}
		if err != nil {
			return nil, err
		}
		encoder := json.NewEncoder(file)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(entry); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func exportCredentialGroup(tx *gorm.DB, typ string) (credentialArchiveEntry, error) {
	entry := credentialArchiveEntry{Format: 1, Type: typ}
	if typ == cloudflareType {
		var accounts []models.CloudflareAccount
		if err := tx.Order("id").Find(&accounts).Error; err != nil {
			return entry, err
		}
		rows := make([]credentialCloudflare, 0, len(accounts))
		for _, account := range accounts {
			rows = append(rows, credentialCloudflare{CloudflareAccount: account, Token: string(account.Token)})
		}
		entry.Accounts = rows
		return entry, nil
	}

	var accounts []models.ProviderAccount
	if err := tx.Where("type = ?", typ).Order("id").Find(&accounts).Error; err != nil {
		return entry, err
	}
	rows := make([]credentialAccount, 0, len(accounts))
	for _, account := range accounts {
		raw := json.RawMessage(account.Credentials)
		if !json.Valid(raw) {
			raw, _ = json.Marshal(string(account.Credentials))
		}
		rows = append(rows, credentialAccount{
			ProviderAccount: account, Credentials: raw, LightsailNetworkProfile: account.LightsailNetworkProfile,
		})
	}
	entry.Accounts = rows
	err := tx.Model(&models.Server{}).
		Select("id", "provider_account_id", "name", "provider_ref", "region", "ssh_user", "ssh_private_key").
		Where("provider_account_id IN (?) AND ssh_private_key <> ''",
			tx.Model(&models.ProviderAccount{}).Select("id").Where("type = ?", typ)).
		Order("id").Find(&entry.SSHKeys).Error
	return entry, err
}

func CredentialsFileName() string {
	return "microserver-credentials-" + time.Now().Format("2006-01-02-1504") + ".zip"
}
