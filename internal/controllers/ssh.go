package controllers

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/secret"
	"microserver/internal/services/sshx"
)

type sshTarget struct {
	IP   string `json:"ip"`
	Port int    `json:"ssh_port"`
}

var nonPublicSSHNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func (t *sshTarget) validate() error {
	ip, err := netip.ParseAddr(strings.TrimSpace(t.IP))
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return errors.New("آدرس IPv4 عمومی سرور را وارد کنید")
	}
	for _, block := range nonPublicSSHNetworks {
		if block.Contains(ip) {
			return errors.New("آدرس IPv4 عمومی سرور را وارد کنید")
		}
	}
	t.IP = ip.String()
	if t.Port == 0 {
		t.Port = 22
	}
	if t.Port < 1 || t.Port > 65535 {
		return errors.New("پورت SSH نامعتبر است")
	}
	return nil
}

type sshLogin struct {
	User       string `json:"ssh_user"`
	Password   string `json:"ssh_password"`
	PrivateKey string `json:"ssh_private_key"`
	Passphrase string `json:"ssh_key_passphrase"`
}

func (login sshLogin) apply(s *models.Server) error {
	user, key := strings.TrimSpace(login.User), strings.TrimSpace(login.PrivateKey)
	if !awsSSHUser.MatchString(user) || len(login.Password) > 1024 || len(key) > 32768 || len(login.Passphrase) > 1024 {
		return errors.New("نام کاربری یا اطلاعات ورود SSH نامعتبر است")
	}
	if _, err := sshx.LoginAuth(login.Password, key, login.Passphrase); err != nil {
		return err
	}
	s.SSHUser, s.SSHPassword, s.SSHPrivateKey, s.SSHKeyPassphrase = user, secret.String(login.Password), secret.String(key), secret.String(login.Passphrase)
	return nil
}

func (a *App) sshCredentialTransport(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	_, secure := a.probeSource(c)
	if secure {
		return nil
	}
	// Local development can use plain HTTP on an actual loopback address.
	// An untrusted forwarding header never confers HTTPS or local access.
	host := c.Get(fiber.HeaderHost)
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	addr, _ := netip.ParseAddr(strings.Trim(host, "[]"))
	if c.Context().RemoteIP().IsLoopback() && (addr.IsLoopback() || strings.EqualFold(host, "localhost")) &&
		c.Get("X-Forwarded-For") == "" && c.Get("X-Forwarded-Proto") == "" && c.Get("Forwarded") == "" {
		return nil
	}
	return fiber.NewError(fiber.StatusForbidden, "برای دریافت اطلاعات ورود SSH از HTTPS استفاده کنید")
}

func (a *App) ProbeSSH(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	var t sshTarget
	if err := c.BodyParser(&t); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	if err := t.validate(); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Second)
	defer cancel()
	fingerprint, err := sshx.ProbeHost(ctx, t.IP, t.Port)
	if err != nil || fingerprint == "" {
		return errJSON(c, fiber.StatusBadGateway, "خواندن اثر انگشت SSH ناموفق بود. IP و پورت سرور را بررسی کنید")
	}
	return c.JSON(fiber.Map{"ssh_host_fingerprint": fingerprint})
}

func (a *App) AttachSSH(c *fiber.Ctx) error {
	if err := a.sshCredentialTransport(c); err != nil {
		return err
	}
	var in struct {
		sshTarget
		sshLogin
		Name            string `json:"name"`
		Fingerprint     string `json:"ssh_host_fingerprint"`
		ReplaceExisting bool   `json:"replace_existing"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	if err := in.sshTarget.validate(); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	name, fingerprint := strings.TrimSpace(in.Name), strings.TrimSpace(in.Fingerprint)
	if len(name) > 100 || !sshFingerprint.MatchString(fingerprint) || !in.ReplaceExisting {
		return errJSON(c, fiber.StatusBadRequest, "اثر انگشت معتبر و تأیید حذف نصب قبلی لازم است")
	}
	s := &models.Server{Name: name, IPv4: in.IP, SSHPort: in.Port, SSHHostKey: fingerprint}
	if err := in.sshLogin.apply(s); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 35*time.Second)
	defer cancel()
	job, err := a.Orch.AttachSSH(ctx, s, source(c))
	if errors.Is(err, orchestrator.ErrSSHAlreadyAttached) {
		return errJSON(c, fiber.StatusConflict, err.Error())
	}
	if err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"server_id": s.ID, "job": job})
}

func (a *App) UpdateAttachedSSH(c *fiber.Ctx) error {
	if err := a.sshCredentialTransport(c); err != nil {
		return err
	}
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var in sshLogin
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	update := &models.Server{SSHPort: s.SSHPort}
	if err := in.apply(update); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	if err := a.Orch.UpdateAttachedSSH(ctx, s, update); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (a *App) ResumeSSHSetup(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	job, err := a.Orch.ResumeSSHSetup(s.ID, source(c))
	if err != nil {
		return errJSON(c, fiber.StatusConflict, err.Error())
	}
	return c.Status(fiber.StatusAccepted).JSON(job)
}

func sshServerAction(s *models.Server, kind string) error {
	if !s.SSHAttached {
		return nil
	}
	switch kind {
	case orchestrator.KindRotate, orchestrator.KindNodeJoin, orchestrator.KindNodeLeave, "replace", "schedule-delete":
		return orchestrator.ErrSSHProviderOperation
	}
	if kind != orchestrator.KindDelete && kind != "ssh-detach" && (s.SSHSetup != "" || s.Status == models.ServerDeleting) {
		return orchestrator.ErrSSHSetupState
	}
	return nil
}
