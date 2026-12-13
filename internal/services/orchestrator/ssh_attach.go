package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/settings"
	"microserver/internal/services/sshx"
)

const (
	sshSetupReset     = "reset"
	sshSetupInstall   = "install"
	sshSetupConfigure = "configure"
	sshSetupPublish   = "publish"
)

var (
	ErrSSHAlreadyAttached   = errors.New("سروری با این IP قبلاً در پنل ثبت شده است")
	ErrSSHSetupState        = errors.New("سرور در وضعیت مناسب برای این عملیات نیست")
	ErrSSHProviderOperation = errors.New("این عملیات به حساب ارائه‌دهنده نیاز دارد")
	errSSHRootRequired      = errors.New("برای نصب، کاربر root یا sudo بدون گذرواژه لازم است")
)

func connectAttachedSSH(ctx context.Context, s *models.Server) (Remote, string, error) {
	auth, err := sshx.LoginAuth(string(s.SSHPassword), string(s.SSHPrivateKey), string(s.SSHKeyPassphrase))
	if err != nil {
		return nil, "", err
	}
	c, err := sshx.DialLogin(ctx, s.IPv4, s.SSHPort, s.SSHUser, s.SSHHostKey, auth)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "host key changed"):
			return nil, "", errors.New("اثر انگشت میزبان SSH مطابقت ندارد")
		case strings.Contains(err.Error(), "unable to authenticate"):
			return nil, "", errors.New("ورود SSH ناموفق بود. نام کاربری، رمز یا کلید را بررسی کنید")
		default:
			return nil, "", errors.New("اتصال SSH برقرار نشد. IP، پورت و دسترسی شبکه را بررسی کنید")
		}
	}
	if s.SSHUser != "root" {
		return sudoRemote{Remote: c}, c.HostKey, nil
	}
	return c, c.HostKey, nil
}

func (o *Orchestrator) validateAttachedSSH(ctx context.Context, s *models.Server, inspect bool) error {
	remote, hostKey, err := o.Connect(ctx, s)
	if err != nil {
		return err
	}
	defer remote.Close()
	out, err := remote.Run(ctx, "id -u", nil)
	if err != nil || strings.TrimSpace(out) != "0" {
		return errSSHRootRequired
	}
	if inspect {
		if err := inspectSSHInstallation(ctx, remote); err != nil {
			return err
		}
	}
	if hostKey != "" {
		s.SSHHostKey = hostKey
	}
	return nil
}

func (o *Orchestrator) AttachSSH(ctx context.Context, s *models.Server, source string) (*models.Job, error) {
	s.SSHAttached = true
	s.SSHSetup = sshSetupReset
	s.IPFamily, s.XUIScheme = models.FamilyV4, "http"
	s.Status, s.SyncStatus = models.ServerInstalling, models.SyncPending
	s.IPSince = timeNow()
	if s.Name == "" {
		s.Name = "ssh-" + s.IPv4
	}
	if err := o.validateAttachedSSH(ctx, s, true); err != nil {
		return nil, err
	}
	newIdentity(s, nil)

	var job *models.Job
	err := o.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&models.Server{}).Where("ipv4 = ? AND status <> ?", s.IPv4, models.ServerDeleted).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return ErrSSHAlreadyAttached
		}
		// The existing foreign key is nullable. Omit the Go zero value so
		// SQLite stores NULL instead of a reference to account zero.
		if err := tx.Omit("ProviderAccountID", "ProviderAccount").Create(s).Error; err != nil {
			return err
		}
		var err error
		job, err = o.Engine.CreateQueued(tx, KindSSHSetup, &s.ID, struct{}{}, source)
		return err
	})
	if err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) || strings.Contains(err.Error(), "UNIQUE constraint failed: servers.ipv4") {
			return nil, ErrSSHAlreadyAttached
		}
		return nil, err
	}
	o.Engine.Dispatch(job)
	return job, nil
}

func (o *Orchestrator) UpdateAttachedSSH(ctx context.Context, s, replacement *models.Server) error {
	if !s.SSHAttached || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return ErrSSHSetupState
	}
	replacement.ID, replacement.IPv4, replacement.SSHHostKey, replacement.SSHAttached = s.ID, s.IPv4, s.SSHHostKey, true
	if err := o.validateAttachedSSH(ctx, replacement, false); err != nil {
		return err
	}
	res := o.DB.WithContext(ctx).Model(&models.Server{}).
		Where("id = ? AND ssh_attached = ? AND status NOT IN ?", s.ID, true, []string{models.ServerDeleting, models.ServerDeleted}).
		Select("ssh_user", "ssh_port", "ssh_password", "ssh_private_key", "ssh_key_passphrase", "ssh_host_key").Updates(replacement)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrSSHSetupState
	}
	o.publishServer(s.ID)
	return nil
}

func (o *Orchestrator) ResumeSSHSetup(id uint, source string) (*models.Job, error) {
	var job *models.Job
	created := false
	err := o.DB.Transaction(func(tx *gorm.DB) error {
		var s models.Server
		if err := tx.First(&s, id).Error; err != nil {
			return err
		}
		if !s.SSHAttached || s.SSHSetup == "" || s.Status == models.ServerDeleting || s.Status == models.ServerDeleted {
			return ErrSSHSetupState
		}
		var active models.Job
		err := tx.Where("server_id = ? AND kind IN ? AND status IN ?", id,
			[]string{KindSSHSetup, KindDelete}, []string{models.JobQueued, models.JobRunning}).First(&active).Error
		switch {
		case err == nil && active.Kind == KindDelete:
			return ErrSSHSetupState
		case err == nil:
			job = &active
			return nil
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return err
		}
		job, err = o.Engine.CreateQueued(tx, KindSSHSetup, &id, struct{}{}, source)
		created = err == nil
		return err
	})
	if err == nil && created {
		o.Engine.Dispatch(job)
	}
	return job, err
}

func (o *Orchestrator) setupSSHServer(ctx context.Context, r *jobs.Run) error {
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if !s.SSHAttached || s.Status == models.ServerDeleting || s.Status == models.ServerDeleted {
		return ErrSSHSetupState
	}
	if s.SSHSetup == "" {
		return nil
	}
	if err := o.prepareSSHPanel(ctx, r, s); err != nil {
		return o.fail(r, s, err)
	}
	if s.SSHSetup != sshSetupPublish {
		return o.fail(r, s, ErrSSHSetupState)
	}

	g, err := o.gate(ctx, r, s)
	if err != nil {
		return o.fail(r, s, err)
	}
	if !g.none() && o.Settings.Bool(settings.VPNPanelAuto) {
		if err := o.uploadLinks(ctx, r, s, "", g.only()); err != nil {
			return o.fail(r, s, fmt.Errorf("انتشار کانفیگ‌ها ناموفق بود: %w", err))
		}
	}
	r.Step("check reachability from Iran")
	res := o.Check(ctx, s.PublicIP(), o.checkPort(s))
	if err := ctx.Err(); err != nil {
		return err
	}
	o.recordCheck(r, s, res)
	s.Status = models.ServerActive
	if res.Verdict == checker.Filtered {
		s.Status = models.ServerFiltered
	}
	s.SSHSetup, s.LastError = "", ""
	if err := o.DB.Model(s).Select("ssh_setup", "status", "last_error").Updates(s).Error; err != nil {
		return err
	}
	r.PublishServer(s)
	o.startWatch(s, 0)
	o.QueueSmartSync(false)
	o.notify("✅ سرور SSH %s راه‌اندازی شد", s.Name)
	return nil
}

func (o *Orchestrator) prepareSSHPanel(ctx context.Context, r *jobs.Run, s *models.Server) error {
	if s.SSHSetup == sshSetupPublish {
		return nil
	}
	o.setStatus(r, s, models.ServerInstalling)
	remote, _, err := o.Connect(ctx, s)
	if err != nil {
		return err
	}
	defer remote.Close()
	if s.SSHSetup == sshSetupReset {
		r.Step("remove any previous 3x-ui installation")
		if err := resetSSHInstallation(ctx, remote); err != nil {
			return err
		}
		if err := o.saveSSHStage(s, sshSetupInstall); err != nil {
			return err
		}
	}
	if s.SSHSetup == sshSetupInstall {
		r.Step("install 3x-ui")
		recovered, err := o.recoverPanelInstallation(ctx, r, s, remote)
		if err != nil {
			return err
		}
		if !recovered {
			if err := o.installPanel(ctx, r, s, remote, ""); err != nil {
				return err
			}
		}
		if err := o.saveSSHStage(s, sshSetupConfigure); err != nil {
			return err
		}
	}
	if s.SSHSetup == sshSetupConfigure {
		r.Step("apply template")
		o.setStatus(r, s, models.ServerConfiguring)
		if err := o.applyWith(ctx, r, s, remote); err != nil {
			return err
		}
		return o.saveSSHStage(s, sshSetupPublish)
	}
	return nil
}

func (o *Orchestrator) saveSSHStage(s *models.Server, stage string) error {
	if err := o.DB.Model(s).Update("ssh_setup", stage).Error; err != nil {
		return err
	}
	s.SSHSetup = stage
	return nil
}

func (o *Orchestrator) detachSSH(ctx context.Context, r *jobs.Run, s *models.Server) error {
	if s.Status == models.ServerDeleted {
		return nil
	}
	r.Step("remove SSH server from management")
	if err := o.DB.Model(s).Update("status", models.ServerDeleting).Error; err != nil {
		return err
	}
	s.Status = models.ServerDeleting
	r.PublishServer(s)
	o.retireResources(ctx, r, s)
	if err := ctx.Err(); err != nil {
		return err
	}
	s.Status, s.SSHSetup, s.SSHHostKey = models.ServerDeleted, "", ""
	s.SSHPassword, s.SSHPrivateKey, s.SSHKeyPassphrase = "", "", ""
	s.XUIToken, s.XUIPassword, s.DeleteAt = "", "", nil
	if err := o.DB.Model(s).Select("status", "ssh_setup", "ssh_host_key", "ssh_password", "ssh_private_key",
		"ssh_key_passphrase", "xui_token", "xui_password", "delete_at").Updates(s).Error; err != nil {
		return err
	}
	r.PublishServer(s)
	o.QueueSmartSync(false)
	o.notify("سرور %s از مدیریت پنل حذف شد", s.Name)
	return nil
}
