package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"microserver/internal/models"
	"microserver/internal/services/settings"
)

type attachedSSHRemote struct {
	fakeRemote
	mu               sync.Mutex
	inspection       string
	resetCount       int
	installCount     int
	failFirstInstall bool
	installed        bool
}

func (r *attachedSSHRemote) Run(ctx context.Context, cmd string, logLine func(string)) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case cmd == "id -u":
		return "0", nil
	case strings.Contains(cmd, "rm -rf --one-file-system"):
		r.resetCount++
		r.installed = false
		return "Removed '/etc/systemd/system/multi-user.target.wants/x-ui.service'.\n" + sshInstallResultPrefix + "ready\n", nil
	case strings.Contains(cmd, "unsupported-os"):
		return sshInstallResultPrefix + r.inspection + "\n", nil
	case strings.Contains(cmd, "XUI_NONINTERACTIVE"):
		r.installCount++
		if r.failFirstInstall && r.installCount == 1 {
			return "test remote output", errors.New("test installer interrupted")
		}
		r.installed = true
		return "", nil
	default:
		return r.fakeRemote.Run(ctx, cmd, logLine)
	}
}

func (r *attachedSSHRemote) ReadFile(ctx context.Context, path string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.installed {
		return "", errors.New("not installed")
	}
	return r.fakeRemote.ReadFile(ctx, path)
}

func TestAttachSSHWithoutProviderResumesAfterResetAndCleansUpManagement(t *testing.T) {
	o, prov, _, dest, _, _ := setup(t)
	remote := &attachedSSHRemote{inspection: "ready", failFirstInstall: true}
	o.Connect = func(_ context.Context, _ *models.Server) (Remote, string, error) {
		return remote, "ssh-ed25519 pinned", nil
	}
	if err := o.Settings.Set(map[string]string{settings.VPNPanelAuto: "true"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := &models.Server{IPv4: "192.0.2.42", SSHPort: 22, SSHUser: "root", SSHPassword: "original test password", SSHHostKey: "SHA256:test"}
	job, err := o.AttachSSH(ctx, s, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobFailed || strings.Contains(done.Error, "test remote output") ||
		strings.Contains(done.Params, "original test password") {
		t.Fatalf("setup failure = %s %s", done.Status, done.Error)
	}
	var stored struct {
		ProviderAccountID *uint
		SSHPassword       string
		SSHSetup          string
	}
	if err := o.DB.Raw("SELECT provider_account_id, ssh_password, ssh_setup FROM servers WHERE id = ?", s.ID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.ProviderAccountID != nil || !strings.HasPrefix(stored.SSHPassword, "enc:v1:") || stored.SSHSetup != sshSetupInstall {
		t.Fatalf("unexpected stored attachment state: stage=%s provider=%v", stored.SSHSetup, stored.ProviderAccountID)
	}
	duplicate := &models.Server{IPv4: s.IPv4, SSHPort: 22, SSHUser: "root", SSHPassword: "duplicate"}
	if _, err := o.AttachSSH(ctx, duplicate, "test"); !errors.Is(err, ErrSSHAlreadyAttached) {
		t.Fatalf("duplicate attachment: %v", err)
	}
	job, err = o.ResumeSSHSetup(s.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("resume = %s %s", done.Status, done.Error)
	}
	if err := o.DB.Preload("ProviderAccount").First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !s.SSHAttached || s.ProviderAccount != nil || s.SSHSetup != "" || s.Status != models.ServerActive ||
		s.XUIPort == 0 || s.AppliedHash == "" || s.UploadedAt == nil {
		t.Fatalf("attachment did not finish: status=%q stage=%q port=%d synced=%q uploaded=%v", s.Status, s.SSHSetup, s.XUIPort, s.AppliedHash, s.UploadedAt)
	}
	if err := o.UpdateAttachedSSH(ctx, s, &models.Server{SSHPort: 22, SSHUser: "root", SSHPassword: "new test password"}); err != nil {
		t.Fatal(err)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(s)
	if err != nil || s.SSHPassword != "new test password" || strings.Contains(string(payload), "new test password") {
		t.Fatal("updated SSH password was not stored privately")
	}
	if _, err := o.QueueReplace(s, "test", "test"); !errors.Is(err, ErrSSHProviderOperation) {
		t.Fatalf("replace attached server: %v", err)
	}
	job, err = o.DeleteServer(s.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("detach = %s %s", done.Status, done.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.Status != models.ServerDeleted || s.SSHPassword != "" || s.SSHPrivateKey != "" || len(prov.deleted) != 0 {
		t.Fatalf("detach did not clear local credentials or attempted a provider delete")
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if remote.resetCount != 1 || remote.installCount != 2 || !remote.installed {
		t.Fatalf("resets=%d installs=%d still installed=%v", remote.resetCount, remote.installCount, remote.installed)
	}
	dest.mu.Lock()
	defer dest.mu.Unlock()
	if len(dest.removed) == 0 {
		t.Fatal("detach left the published address")
	}
}

func TestAttachSSHRejectsUnsupportedPanelBeforeCreatingServer(t *testing.T) {
	o, _, _, _, _, _ := setup(t)
	remote := &attachedSSHRemote{inspection: "postgres-install"}
	o.Connect = func(_ context.Context, _ *models.Server) (Remote, string, error) {
		return remote, "ssh-ed25519 pinned", nil
	}
	s := &models.Server{IPv4: "192.0.2.42", SSHPort: 22, SSHUser: "root", SSHPassword: "test"}
	if _, err := o.AttachSSH(context.Background(), s, "test"); err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("unsupported setup: %v", err)
	}
	if s.ID != 0 || remote.resetCount != 0 {
		t.Fatalf("unsupported setup created a server or started reset")
	}
}

func TestSSHInstallationResultDistinguishesSudoAndSystemctlOutput(t *testing.T) {
	ready := sshInstallResultPrefix + "ready\n"
	disableOutput := "Removed '/etc/systemd/system/multi-user.target.wants/x-ui.service'.\n"
	for _, test := range []struct {
		out  string
		err  error
		want string
	}{
		{disableOutput + ready, nil, ""},
		{ready + disableOutput, nil, ""},
		{disableOutput, nil, "دریافت نشد"},
		{ready + ready, nil, "نامعتبر"},
		{ready, errors.New("exit 1"), "ناموفق"},
		{sshInstallResultPrefix + "root-required", nil, "sudo"},
		{sshInstallResultPrefix + "service-layout", nil, "systemd"},
	} {
		err := sshInstallationResult(test.out, test.err)
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("result for %q: got %v, want %q", test.out, err, test.want)
		}
	}
}
