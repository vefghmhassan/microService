package backup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/yeka/zip"
	"gorm.io/gorm"

	"microserver/internal/database"
	"microserver/internal/models"
	"microserver/internal/services/secret"
	"microserver/internal/services/sshx"
)

func initKey(t *testing.T, b byte) {
	t.Helper()
	if err := secret.Init(bytes.Repeat([]byte{b}, 32)); err != nil {
		t.Fatal(err)
	}
}

func openDB(t *testing.T, dir string) *gorm.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s, err := db.DB(); err == nil {
			s.Close()
		}
	})
	return db
}

func TestModelsCovered(t *testing.T) {
	typ := func(list []any) map[reflect.Type]bool {
		out := map[reflect.Type]bool{}
		for _, m := range list {
			out[reflect.TypeOf(m)] = true
		}
		return out
	}
	have := typ(append(ConfigModels(), HistoryModels()...))
	want := typ(models.All())
	for k := range want {
		if !have[k] {
			t.Errorf("%v is in models.All() but not in the backup lists", k)
		}
	}
	for k := range have {
		if !want[k] {
			t.Errorf("%v is in the backup lists but not in models.All()", k)
		}
	}
}

func seed(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	u := models.AdminUser{Username: "boss"}
	if err := u.SetPassword("pw-123456"); err != nil {
		t.Fatal(err)
	}
	ok := true
	for _, v := range []any{
		&u,
		&models.ProviderAccount{Name: "hz", Type: "hetzner", Credentials: "api-key-xyz", Enabled: true},
		&models.CloudflareAccount{Name: "cf", Token: "cf-token", AcmeEmail: "a@b.c", Enabled: true},
		&models.Server{Name: "s1", ProviderAccountID: 1, IPv4: "1.2.3.4", Status: models.ServerActive,
			XUIPassword: "xui-pass", XUIToken: "xui-token", LastCheckAt: &now, LastCheckOK: &ok},
		&models.Destination{Name: "d", URL: "https://x", Password: "dest-pass", Enabled: true},
		&models.Setting{Key: "telegram.token", Value: mustEnc(t, "tg-token")},
		&models.Setting{Key: "check.min_ok", Value: "3"},
		&models.Job{Kind: "check", Status: "done"},
	} {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("%T: %v", v, err)
		}
	}
}

func mustEnc(t *testing.T, s string) string {
	v, err := secret.Encrypt(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRoundTripAcrossMasterKeys(t *testing.T) {
	for _, pw := range []string{"", "s3cret"} {
		t.Run("password="+pw, func(t *testing.T) {
			initKey(t, 1)
			srcDir := t.TempDir()
			src := openDB(t, srcDir)
			seed(t, src)
			if _, err := sshx.LoadOrCreateKey(srcDir); err != nil {
				t.Fatal(err)
			}
			originalKey, err := os.ReadFile(filepath.Join(srcDir, sshKeyFile))
			if err != nil {
				t.Fatal(err)
			}
			f, err := Export(src, srcDir, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := f.Tables["jobs"]; ok {
				t.Fatal("history exported without asking")
			}
			raw, err := Encode(f, pw)
			if err != nil {
				t.Fatal(err)
			}
			if IsEncrypted(raw) != (pw != "") {
				t.Fatalf("encrypted=%v with password %q", IsEncrypted(raw), pw)
			}
			if pw != "" && bytes.Contains(raw, []byte("boss")) {
				t.Fatal("plain text in an encrypted backup")
			}

			// Another install: another master key, data of its own.
			initKey(t, 2)
			dstDir := t.TempDir()
			dst := openDB(t, dstDir)
			if err := dst.Create(&models.ProviderAccount{Name: "other", Type: "vultr"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := dst.Create(&models.Job{Kind: "old", Status: "done"}).Error; err != nil {
				t.Fatal(err)
			}
			g, err := Decode(raw, pw)
			if err != nil {
				t.Fatal(err)
			}
			restoreID, err := Stage(dstDir, g)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Stage(dstDir, g); !errors.Is(err, ErrRestorePending) {
				t.Fatalf("concurrent stage: %v", err)
			}
			applied, err := ApplyPending(dst, dstDir)
			if err != nil || !applied {
				t.Fatalf("applied=%v err=%v", applied, err)
			}
			if _, err := os.Stat(filepath.Join(dstDir, PendingFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("pending file left behind")
			}
			if RestoreStatus(dstDir, restoreID) != "applied" || RestoreStatus(dstDir, "wrong-id") != "" {
				t.Fatal("unexpected restore status")
			}

			var provs []models.ProviderAccount
			dst.Find(&provs)
			if len(provs) != 1 || provs[0].Name != "hz" || provs[0].Credentials != "api-key-xyz" {
				t.Fatalf("providers: %+v", provs)
			}
			var cf models.CloudflareAccount
			if err := dst.First(&cf).Error; err != nil || cf.Token != "cf-token" {
				t.Fatalf("cloudflare: %+v %v", cf, err)
			}
			var s models.Server
			if err := dst.First(&s).Error; err != nil {
				t.Fatal(err)
			}
			if s.XUIPassword != "xui-pass" || s.XUIToken != "xui-token" || s.LastCheckAt == nil || s.LastCheckOK == nil || !*s.LastCheckOK {
				t.Fatalf("server: %+v", s)
			}
			var d models.Destination
			if dst.First(&d); d.Password != "dest-pass" {
				t.Fatalf("destination password %q", d.Password)
			}
			var u models.AdminUser
			if dst.First(&u); u.Username != "boss" || !u.CheckPassword("pw-123456") {
				t.Fatalf("admin: %+v", u)
			}
			var tg models.Setting
			dst.First(&tg, "key = ?", "telegram.token")
			if plain, err := secret.Decrypt(tg.Value); err != nil || plain != "tg-token" {
				t.Fatalf("setting: %q %v", plain, err)
			}
			var jobs int64
			dst.Model(&models.Job{}).Count(&jobs)
			if jobs != 0 {
				t.Fatalf("history not cleared: %d jobs", jobs)
			}
			key, _ := os.ReadFile(filepath.Join(dstDir, sshKeyFile))
			if !bytes.Equal(key, originalKey) {
				t.Fatal("panel SSH key changed during restore")
			}
			// New rows get IDs after the imported ones.
			p := models.ProviderAccount{Name: "new", Type: "vultr"}
			if err := dst.Create(&p).Error; err != nil || p.ID <= provs[0].ID {
				t.Fatalf("new id %d: %v", p.ID, err)
			}
		})
	}
}

const awsTestCredentials = `{"access_key_id":"test-access","secret_access_key":"test-secret","session_token":"test-session","region":"eu-west-1"}`

func seedAWS(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, typ := range []string{"aws_ec2", "aws_lightsail"} {
		account := models.ProviderAccount{
			Name: typ, Type: typ, Credentials: awsTestCredentials, Enabled: true,
			LightsailStaticIPRotation: typ == "aws_lightsail",
			LightsailNetworkProfile: models.LightsailNetworkProfile{
				Enabled: typ == "aws_lightsail",
				Ports:   []models.LightsailPort{{Port: 8443, Protocol: "tcp"}},
			},
		}
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		server := models.Server{
			Name: typ, ProviderAccountID: account.ID, ProviderRef: "eu-west-1/test", AWSIdentity: typ + "-identity",
			SSHUser: "ubuntu", SSHPrivateKey: "test-ssh", SSHHostKey: "test-host", Status: models.ServerActive,
			AWSOperation: `{"phase":"waiting"}`, AWSPublications: `[{"name":"test-publication"}]`,
			LightsailNetworkReport: &models.LightsailNetworkReport{JobID: 2},
			XUIPassword:            "test-panel-pass", XUIToken: "test-panel-token",
		}
		if err := db.Create(&server).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestFullBackupRestoresAWS(t *testing.T) {
	initKey(t, 1)
	dir := t.TempDir()
	src := openDB(t, dir)
	seed(t, src)
	seedAWS(t, src)
	f, err := Export(src, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Encode(f, "backup-password")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(raw, "backup-password")
	if err != nil {
		t.Fatal(err)
	}
	summary := decoded.Summary(true)
	want := []ProviderSummary{
		{Type: "aws_ec2", Accounts: 1, Credentials: 1, SSHKeys: 1},
		{Type: "aws_lightsail", Accounts: 1, Credentials: 1, SSHKeys: 1},
		{Type: "cloudflare", Accounts: 1, Credentials: 1},
		{Type: "hetzner", Accounts: 1, Credentials: 1},
	}
	if !reflect.DeepEqual(summary.Providers, want) {
		t.Fatalf("unexpected provider summary: %+v", summary.Providers)
	}
	payload, err := json.Marshal(summary)
	if err != nil || bytes.Contains(payload, []byte("test-secret")) || bytes.Contains(payload, []byte("test-session")) {
		t.Fatal("unexpected secrets in backup summary")
	}

	initKey(t, 2)
	dst := openDB(t, t.TempDir())
	if err := Apply(dst, "", decoded); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"aws_ec2", "aws_lightsail"} {
		var server models.Server
		if err := dst.Preload("ProviderAccount").First(&server, "name = ?", typ).Error; err != nil {
			t.Fatal(err)
		}
		a := server.ProviderAccount
		if a == nil || a.Type != typ || a.Credentials != awsTestCredentials {
			t.Fatalf("AWS credentials or account association lost for %s", typ)
		}
		if a.LightsailStaticIPRotation != (typ == "aws_lightsail") || len(a.LightsailNetworkProfile.Ports) != 1 ||
			a.LightsailNetworkProfile.Ports[0].Port != 8443 || a.LightsailNetworkProfile.Enabled != (typ == "aws_lightsail") {
			t.Fatalf("AWS network settings lost for %s", typ)
		}
		if server.SSHPrivateKey != "test-ssh" || server.SSHHostKey != "test-host" || server.SSHUser != "ubuntu" ||
			server.AWSIdentity != typ+"-identity" || server.AWSOperation != `{"phase":"waiting"}` ||
			server.AWSPublications != `[{"name":"test-publication"}]` || server.LightsailNetworkReport == nil ||
			server.LightsailNetworkReport.JobID != 2 || server.XUIPassword != "test-panel-pass" || server.XUIToken != "test-panel-token" {
			t.Fatalf("AWS server data lost for %s", typ)
		}
	}
	var job models.Job
	if err := dst.First(&job).Error; err != nil || job.Kind != "check" {
		t.Fatalf("history not restored: %v", err)
	}
}

func TestCredentialZIP(t *testing.T) {
	initKey(t, 1)
	db := openDB(t, t.TempDir())
	seed(t, db)
	seedAWS(t, db)
	for _, password := range []string{"", "archive-password"} {
		raw, err := ExportCredentials(db, []string{"aws_lightsail", "cloudflare"}, password)
		if err != nil {
			t.Fatal(err)
		}
		r, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if len(r.File) != 2 || r.File[0].Name != "aws_lightsail.json" || r.File[1].Name != "cloudflare.json" {
			t.Fatal("ZIP must have one file per selected provider")
		}
		for i, file := range r.File {
			if file.IsEncrypted() != (password != "") {
				t.Fatal("unexpected ZIP encryption")
			}
			if password != "" {
				file.SetPassword("wrong")
				if rd, err := file.Open(); err == nil {
					rd.Close()
					t.Fatal("wrong ZIP password accepted")
				}
				file.SetPassword(password)
			}
			fd, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(fd)
			fd.Close()
			if err != nil {
				t.Fatal(err)
			}
			var entry struct {
				Accounts []struct {
					Credentials map[string]string `json:"credentials"`
					Token       string            `json:"token"`
				} `json:"accounts"`
				SSHKeys []credentialSSH `json:"ssh_keys"`
			}
			if err := json.Unmarshal(data, &entry); err != nil || len(entry.Accounts) != 1 {
				t.Fatalf("invalid credential entry: %v", err)
			}
			if i == 0 && (entry.Accounts[0].Credentials["session_token"] != "test-session" ||
				entry.Accounts[0].Credentials["secret_access_key"] != "test-secret" ||
				len(entry.SSHKeys) != 1 || entry.SSHKeys[0].SSHPrivateKey != "test-ssh") {
				t.Fatal("AWS keys missing from archive")
			}
			if i == 1 && entry.Accounts[0].Token != "cf-token" {
				t.Fatal("Cloudflare token missing from archive")
			}
		}
		if _, err := Decode(raw, password); err == nil {
			t.Fatal("credentials ZIP accepted as a full restore")
		}
	}
	if _, err := ExportCredentials(db, []string{"missing"}, ""); !errors.Is(err, ErrNoCredentialGroups) {
		t.Fatalf("unknown provider selection: %v", err)
	}
}

func TestFailedRestoreKeepsCurrentData(t *testing.T) {
	initKey(t, 1)
	dir := t.TempDir()
	db := openDB(t, dir)
	seed(t, db)
	key, err := sshx.LoadOrCreateKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()
	f, err := Export(db, srcDir, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sshx.LoadOrCreateKey(srcDir); err != nil {
		t.Fatal(err)
	}
	otherKey, err := os.ReadFile(filepath.Join(srcDir, sshKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	f.SSHKey = string(otherKey)
	admins := f.Tables["admin_users"]
	admins.Rows = append(admins.Rows, admins.Rows[0]) // violates the primary key
	f.Tables["admin_users"] = admins
	id, err := Stage(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := ApplyPending(db, dir); err == nil || applied {
		t.Fatal("invalid backup was applied")
	}
	if RestoreStatus(dir, id) != "failed" {
		t.Fatal("failed restore status unavailable")
	}
	var admin models.AdminUser
	if err := db.First(&admin).Error; err != nil || admin.Username != "boss" {
		t.Fatal("current admin lost on failed restore")
	}
	got, err := sshx.LoadOrCreateKey(dir)
	if err != nil || got.PublicKey != key.PublicKey {
		t.Fatal("current key changed on failed restore")
	}
}

func TestHistoryIncluded(t *testing.T) {
	initKey(t, 1)
	dir := t.TempDir()
	db := openDB(t, dir)
	seed(t, db)
	f, err := Export(db, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Tables["jobs"].Rows) != 1 {
		t.Fatalf("jobs: %+v", f.Tables["jobs"])
	}
}

func TestWrongPassword(t *testing.T) {
	initKey(t, 1)
	dir := t.TempDir()
	db := openDB(t, dir)
	seed(t, db)
	f, err := Export(db, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Encode(f, "right")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(raw, "wrong"); !errors.Is(err, ErrPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := Decode(raw, ""); !errors.Is(err, ErrPassword) {
		t.Fatalf("no password: %v", err)
	}
	if _, err := Decode([]byte("garbage"), ""); err == nil {
		t.Fatal("garbage accepted")
	}
}
