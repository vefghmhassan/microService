package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/providers"
	"microserver/internal/services/secret"
	"microserver/internal/services/settings"
	"microserver/internal/services/sshx"
)

const (
	awsDiscoverPanel = "discover"
	awsInstallPanel  = "install"
	awsApplyTemplate = "template"
)

func awsSSHError(err error) error {
	switch {
	case strings.Contains(err.Error(), "host key changed"):
		return errors.New("اثر انگشت میزبان SSH با مقدار مورد اعتماد مطابقت ندارد")
	case strings.Contains(err.Error(), "unable to authenticate"):
		return errors.New("میزبان کلید SSH را برای این کاربر نپذیرفت. نام کاربر و کلید مجاز Instance را بررسی کنید")
	default:
		return fmt.Errorf("اتصال SSH ناموفق بود: %w", err)
	}
}

// UpdateAWSSSH verifies the credential against the current instance before replacing it.
func (o *Orchestrator) UpdateAWSSSH(ctx context.Context, id uint, replacement *models.Server) error {
	lock := o.awsMutex(id)
	if !lock.TryLock() {
		return errors.New("عملیات دیگری برای این سرور AWS در حال انجام است")
	}
	defer lock.Unlock()
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return err
	}
	if !s.IsAWS() || s.ProviderAccount == nil || !s.ProviderAccount.Enabled || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return errors.New("سرور AWS در دسترس نیست")
	}
	if replacement.SSHHostKey != "" && s.SSHHostKey != "" && !strings.HasPrefix(s.SSHHostKey, "SHA256:") {
		return errors.New("اثر انگشت تأییدشدهٔ این سرور قبلاً ثبت شده است")
	}
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return err
	}
	inst, err := inspectAWS(ctx, life, &s)
	if err != nil {
		return err
	}
	if inst.Status != "running" || net.ParseIP(inst.IPv4).To4() == nil {
		return errors.New("برای تأیید کلید جدید، Instance باید روشن و دارای IPv4 عمومی باشد")
	}
	s.IPv4, s.SSHUser, s.SSHPrivateKey = inst.IPv4, replacement.SSHUser, replacement.SSHPrivateKey
	if replacement.SSHHostKey != "" {
		s.SSHHostKey = replacement.SSHHostKey
	}
	if err := pinAWSHost(ctx, life, &s); err != nil {
		return err
	}
	remote, hostKey, err := o.Connect(ctx, &s)
	if err != nil {
		return awsSSHError(err)
	}
	defer remote.Close()
	s.SSHHostKey = hostKey
	columns := []string{"ssh_user", "ssh_private_key", "ssh_host_key"}
	if replacement.XUIPort != 0 {
		if s.AWSSetup != awsDiscoverPanel {
			return errors.New("تنظیمات دستی 3x-ui فقط هنگام اتصال اولیه قابل وارد کردن است")
		}
		s.XUIPort, s.XUIScheme, s.XUIBasePath, s.XUIToken = replacement.XUIPort, replacement.XUIScheme, replacement.XUIBasePath, replacement.XUIToken
		if _, err := o.PanelFor(&s, remote).ListInbounds(ctx); err != nil {
			return errors.New("خواندن اینباندهای 3x-ui از طریق SSH ناموفق بود. آدرس و توکن API را بررسی کنید")
		}
		columns = append(columns, "xui_port", "xui_scheme", "xui_base_path", "xui_token")
	}
	return o.DB.Model(&s).Select(columns).Updates(&s).Error
}

func (o *Orchestrator) bootstrapAWS(ctx context.Context, r *jobs.Run, s *models.Server, life providers.AWSLifecycle, op *awsOperation) error {
	r.Step("verify AWS instance and SSH")
	inst, err := inspectAWS(ctx, life, s)
	if err != nil {
		return err
	}
	if inst.Status != "running" || net.ParseIP(inst.IPv4).To4() == nil {
		return errors.New("Instance باید روشن و دارای IPv4 عمومی باشد")
	}
	s.IPv4 = inst.IPv4
	pinHost := pinAWSHost
	if op.Provision != nil {
		pinHost = pinNewLightsailHost
	}
	if err := pinHost(ctx, life, s); err != nil {
		return err
	}
	remote, key, err := o.Connect(ctx, s)
	if err != nil {
		return awsSSHError(err)
	}
	defer remote.Close()
	s.SSHHostKey = key
	if err := o.DB.Model(s).Select("ipv4", "ssh_host_key").Updates(s).Error; err != nil {
		return err
	}
	if err := o.prepareAWSPanel(ctx, r, s, remote); err != nil {
		return err
	}
	counters, err := o.PanelFor(s, remote).ListInbounds(ctx)
	if err != nil {
		return errors.New("خواندن اینباندهای 3x-ui از طریق SSH ناموفق بود. تنظیمات پنل و توکن API را بررسی کنید")
	}
	// Installation already reconciles the applied template in applyWith.
	if lightsailNetworkEnabled(s) && (s.AWSSetup != awsApplyTemplate || s.Role == models.RoleMaster) {
		ports, err := o.matchLightsailInbounds(s, counters)
		if err := o.reconcileLightsailNetwork(ctx, r, s, ports, false, err); err != nil {
			return err
		}
	}
	s.AWSSetup, s.Status, s.LastError, s.IPSince = "", models.ServerActive, "", timeNow()
	op.Phase = "complete"
	firstUpload, err := o.awsFirstUploadPending(s)
	if err != nil {
		r.Logf("warn", "vpn-pannel: %v", err)
	}
	var uploadJob *models.Job
	if err := o.DB.Transaction(func(tx *gorm.DB) error {
		if err := resetAWSStats(tx, s.ID, counters); err != nil {
			return err
		}
		if err := o.checkpointAWS(tx, s, op, "aws_setup", "status", "last_error", "ip_since"); err != nil {
			return err
		}
		if firstUpload {
			var err error
			uploadJob, err = o.Engine.CreateQueued(tx, KindUpload, &s.ID, uploadParams{AWSPolicy: true}, "auto")
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	o.poolUse(s)
	r.PublishServer(s)
	if uploadJob != nil {
		o.Engine.Dispatch(uploadJob)
	}
	o.QueueSmartSync(false)
	o.QueueNodeSync()
	return nil
}

func (o *Orchestrator) prepareAWSPanel(ctx context.Context, r *jobs.Run, s *models.Server, remote Remote) error {
	if s.AWSSetup == awsDiscoverPanel && s.XUIPort == 0 {
		r.Step("discover 3x-ui")
		present, err := awsPanelPresent(ctx, remote)
		if err != nil {
			return err
		}
		if present {
			return o.adoptAWSPanel(ctx, r, s, remote)
		}
		if err := o.setAWSSetup(s, awsInstallPanel); err != nil {
			return err
		}
	}
	if s.AWSSetup == awsInstallPanel {
		r.Step("install 3x-ui")
		// The installer might have completed just before the worker stopped.
		recovered, err := o.recoverPanelInstallation(ctx, r, s, remote)
		if err != nil {
			return err
		}
		if !recovered {
			if err := o.installPanel(ctx, r, s, remote, ""); err != nil {
				return err
			}
		}
		if err := o.setAWSSetup(s, awsApplyTemplate); err != nil {
			return err
		}
	}
	if s.AWSSetup == awsApplyTemplate {
		r.Step("apply AWS template")
		o.assignHostname(r, s, 0)
		if err := o.syncDNS(ctx, r, s); err != nil {
			return err
		}
		if s.SSL {
			if err := o.pushCert(ctx, r, s, remote); err != nil {
				return err
			}
		}
		return o.applyWith(ctx, r, s, remote)
	}
	return nil
}

func (o *Orchestrator) setAWSSetup(s *models.Server, stage string) error {
	s.AWSSetup = stage
	return o.DB.Model(s).Select("aws_setup").Updates(s).Error
}

func awsPanelPresent(ctx context.Context, remote Remote) (bool, error) {
	out, err := remote.Run(ctx, `if command -v x-ui >/dev/null 2>&1 || test -x /usr/local/x-ui/x-ui || test -f /etc/x-ui/x-ui.db || [ "$(systemctl show -p LoadState --value x-ui.service 2>/dev/null)" = loaded ]; then printf present; else printf absent; fi`, nil)
	out = strings.TrimSpace(out)
	if err != nil || (out != "present" && out != "absent") {
		return false, errors.New("تشخیص نصب 3x-ui ناموفق بود. دسترسی root یا sudo بدون گذرواژه را بررسی کنید")
	}
	return out == "present", nil
}

func (o *Orchestrator) adoptAWSPanel(ctx context.Context, r *jobs.Run, s *models.Server, remote Remote) error {
	const cli = `xui() { if test -x /usr/local/x-ui/x-ui; then /usr/local/x-ui/x-ui "$@"; else command x-ui "$@"; fi; }; xui `
	settings, err := remote.Run(ctx, cli+"setting -show", nil)
	if err != nil {
		return errors.New("خواندن تنظیمات 3x-ui نصب‌شده ناموفق بود. دسترسی sudo و وضعیت پنل را بررسی کنید")
	}
	s.XUIScheme = "http"
	for _, line := range strings.Split(settings, "\n") {
		field, value, _ := strings.Cut(line, ":")
		switch strings.TrimSpace(field) {
		case "port":
			s.XUIPort, _ = strconv.Atoi(strings.TrimSpace(value))
		case "webBasePath":
			s.XUIBasePath = strings.Trim(strings.TrimSpace(value), "/")
		case "Panel is secure with SSL":
			s.XUIScheme = "https"
		}
	}
	if s.XUIPort < 1 || s.XUIPort > 65535 {
		return errors.New("پورت پنل 3x-ui پیدا نشد. آدرس و توکن را در تنظیمات پیشرفته وارد کنید")
	}
	tokenName := fmt.Sprintf("microserver-%d", s.ID)
	tokenResult, err := remote.Run(ctx, cli+"setting -getApiToken -tokenName "+tokenName+" -tokenScope admin", nil)
	if err == nil {
		for _, line := range strings.Split(tokenResult, "\n") {
			if token, ok := strings.CutPrefix(strings.TrimSpace(line), "apiToken:"); ok {
				s.XUIToken = secret.String(strings.TrimSpace(token))
			}
		}
	}
	if s.XUIToken == "" {
		// Older CLIs only rotate the shared fallback token. If the installer
		// left an admin token, use it to mint a distinct integration token.
		if raw, err := remote.ReadFile(ctx, installResultPath); err == nil {
			candidate := *s
			candidate.XUIToken = secret.String(sshx.ParseEnv(raw)["XUI_API_TOKEN"])
			if creator, ok := o.PanelFor(&candidate, remote).(tokenAPI); ok && candidate.XUIToken != "" {
				if token, err := creator.CreateAPIToken(ctx, tokenName, "admin"); err == nil {
					s.XUIToken = secret.String(token)
				}
			}
		}
	}
	if s.XUIToken == "" {
		return errors.New("ساخت توکن اختصاصی 3x-ui ناموفق بود. آدرس و توکن را در تنظیمات پیشرفته وارد کنید")
	}
	if err := o.waitPanel(ctx, r, s, o.PanelFor(s, remote)); err != nil {
		return errors.New("اتصال به 3x-ui نصب‌شده تأیید نشد. آدرس و توکن را در تنظیمات پیشرفته بررسی کنید")
	}
	return o.savePanelCredentials(s)
}

func (o *Orchestrator) recoverPanelInstallation(ctx context.Context, r *jobs.Run, s *models.Server, remote Remote) (bool, error) {
	if s.XUIPort > 0 && s.XUIToken != "" {
		if _, err := o.PanelFor(s, remote).Status(ctx); err == nil {
			return true, o.finishPanelInstall(ctx, r, s, remote)
		}
	}
	raw, err := remote.ReadFile(ctx, installResultPath)
	if err != nil {
		return false, nil
	}
	env := sshx.ParseEnv(raw)
	port, _ := strconv.Atoi(env["XUI_PANEL_PORT"])
	if port < 1 || port > 65535 || env["XUI_API_TOKEN"] == "" {
		return false, nil
	}
	candidate := *s
	candidate.XUIPort, candidate.XUIScheme, candidate.XUIBasePath = port, "http", strings.Trim(env["XUI_WEB_BASE_PATH"], "/")
	if strings.HasPrefix(env["XUI_ACCESS_URL"], "https://") {
		candidate.XUIScheme = "https"
	}
	candidate.XUIUsername, candidate.XUIPassword, candidate.XUIToken = env["XUI_USERNAME"], secret.String(env["XUI_PASSWORD"]), secret.String(env["XUI_API_TOKEN"])
	candidate.PanelVersion = firstNonEmpty(s.WantPanelVer, o.Settings.Get(settings.XUIVersion))
	if _, err := o.PanelFor(&candidate, remote).Status(ctx); err != nil {
		return false, nil
	}
	*s = candidate
	if err := o.savePanelCredentials(s); err != nil {
		return true, err
	}
	if err := o.setPanelListen(ctx, r, s, remote, o.Settings.Bool(settings.XUIPublic)); err != nil {
		r.Logf("warn", "%v", err)
	}
	return true, o.finishPanelInstall(ctx, r, s, remote)
}

func (o *Orchestrator) savePanelCredentials(s *models.Server) error {
	return o.DB.Model(s).Select("xui_port", "xui_scheme", "xui_base_path", "xui_token", "xui_username", "xui_password", "panel_version").Updates(s).Error
}
