package controllers

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/providers"
	"microserver/internal/services/secret"
)

func (a *App) DetachAWS(c *fiber.Ctx) error {
	id, err := idParam(c)
	if err != nil {
		return err
	}
	j, err := a.Orch.QueueAWSDetach(id, source(c))
	switch {
	case err == nil:
		return c.Status(fiber.StatusAccepted).JSON(j)
	case errors.Is(err, gorm.ErrRecordNotFound):
		return errJSON(c, fiber.StatusNotFound, "server not found")
	case errors.Is(err, orchestrator.ErrAWSDetachOnly), errors.Is(err, orchestrator.ErrServerAlreadyDeleted),
		errors.Is(err, orchestrator.ErrAWSPurgePending):
		return errJSON(c, fiber.StatusConflict, err.Error())
	default:
		return err
	}
}

func (a *App) RenameAWS(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	job, err := a.Orch.QueueAWSRename(s, in.Name, source(c))
	switch {
	case err == nil:
		return c.Status(fiber.StatusAccepted).JSON(job)
	case errors.Is(err, orchestrator.ErrAWSRenameName):
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	case errors.Is(err, orchestrator.ErrAWSRenameUnavailable), errors.Is(err, orchestrator.ErrAWSRenamePending):
		return errJSON(c, fiber.StatusConflict, err.Error())
	default:
		return err
	}
}

func (a *App) LightsailCatalog(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	if acc.Type != "aws_lightsail" || !acc.Enabled {
		return errJSON(c, fiber.StatusBadRequest, "an enabled Lightsail account is required")
	}
	p, err := a.Orch.Provider(acc)
	if err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	launch, ok := p.(providers.LightsailProvisioner)
	if !ok || c.Query("region") == "" {
		return errJSON(c, fiber.StatusBadRequest, "a Lightsail region is required")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	catalog, err := launch.LightsailCatalog(ctx, c.Query("region"))
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(catalog)
}

func (a *App) ProviderInstances(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	if !providers.IsAWS(acc.Type) || !acc.Enabled {
		return errJSON(c, fiber.StatusBadRequest, "an enabled AWS account is required")
	}
	p, err := a.Orch.Provider(acc)
	if err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	life, ok := p.(providers.AWSLifecycle)
	if !ok {
		return errJSON(c, fiber.StatusBadRequest, "provider does not support AWS instances")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	c.Set(fiber.HeaderCacheControl, "no-store")
	list, err := life.Existing(ctx, c.Query("region"))
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(list)
}

var awsSSHUser = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
var sshFingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

type awsCredentials struct {
	SSHUser            string `json:"ssh_user"`
	SSHKey             string `json:"ssh_private_key"`
	SSHHostFingerprint string `json:"ssh_host_fingerprint"`
	PanelURL           string `json:"panel_url"`
	PanelToken         string `json:"panel_token"`
}

func (in awsCredentials) apply(s *models.Server) error {
	s.SSHUser = strings.TrimSpace(in.SSHUser)
	if s.SSHUser == "" {
		s.SSHUser = "ubuntu"
	}
	s.SSHHostKey = strings.TrimSpace(in.SSHHostFingerprint)
	if !awsSSHUser.MatchString(s.SSHUser) || (s.SSHHostKey != "" && !sshFingerprint.MatchString(s.SSHHostKey)) {
		return errors.New("نام کاربر SSH یا اثر انگشت SHA256 میزبان نامعتبر است")
	}
	key := strings.TrimSpace(in.SSHKey)
	if len(key) > 32768 {
		return errors.New("اندازهٔ کلید خصوصی SSH بیشتر از حد مجاز است")
	}
	if _, err := ssh.ParsePrivateKey([]byte(key)); err != nil {
		return errors.New("کلید خصوصی SSH نامعتبر است یا گذرواژه دارد")
	}
	s.SSHPrivateKey = secret.String(key)
	address, token := strings.TrimSpace(in.PanelURL), strings.TrimSpace(in.PanelToken)
	if address == "" && token == "" {
		return nil
	}
	panel, err := url.Parse(address)
	if err != nil || (panel.Scheme != "http" && panel.Scheme != "https") || panel.User != nil ||
		(panel.Hostname() != "127.0.0.1" && panel.Hostname() != "localhost") ||
		panel.RawQuery != "" || panel.Fragment != "" || len(panel.Path) > 64 {
		return errors.New("آدرس داخلی 3x-ui باید HTTP یا HTTPS روی localhost با پورت باشد")
	}
	port, err := strconv.Atoi(panel.Port())
	if err != nil || port < 1 || port > 65535 || token == "" || len(token) > 4096 {
		return errors.New("پورت معتبر و توکن API پنل 3x-ui لازم‌اند")
	}
	s.XUIPort, s.XUIScheme, s.XUIBasePath, s.XUIToken = port, panel.Scheme, panel.Path, secret.String(token)
	return nil
}

func (a *App) AttachAWS(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	var in struct {
		AccountID  uint   `json:"account_id"`
		LocationID uint   `json:"location_id"`
		Ref        string `json:"ref"`
		Identity   string `json:"identity"`
		Name       string `json:"name"`
		awsCredentials
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	s := &models.Server{
		Name: strings.TrimSpace(in.Name), ProviderAccountID: in.AccountID, ProviderRef: in.Ref,
		AWSIdentity: in.Identity, LocationID: in.LocationID,
	}
	if len(s.Name) > 100 || s.ProviderAccountID == 0 || s.ProviderRef == "" || s.AWSIdentity == "" {
		return errJSON(c, fiber.StatusBadRequest, "حساب و Instance معتبر انتخاب کنید")
	}
	if err := in.apply(s); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 45*time.Second)
	defer cancel()
	job, err := a.Orch.AttachAWS(ctx, s, source(c))
	if err != nil {
		if errors.Is(err, orchestrator.ErrAWSRegistered) {
			return errJSON(c, fiber.StatusConflict, "این Instance قبلاً به پنل وصل شده است")
		}
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	if job != nil {
		return c.Status(fiber.StatusAccepted).JSON(s)
	}
	return c.Status(fiber.StatusCreated).JSON(s)
}

func (a *App) UpdateAWSSSH(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	id, err := idParam(c)
	if err != nil {
		return err
	}
	var in awsCredentials
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	var replacement models.Server
	if err := in.apply(&replacement); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 45*time.Second)
	defer cancel()
	if err := a.Orch.UpdateAWSSSH(ctx, id, &replacement); err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (a *App) AWSPower(action string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		s, err := a.server(c)
		if err != nil {
			return err
		}
		j, err := a.Orch.QueueAWSPower(s, action, source(c))
		if err != nil {
			return errJSON(c, fiber.StatusConflict, err.Error())
		}
		return c.Status(fiber.StatusAccepted).JSON(j)
	}
}

func (a *App) ReconnectLightsail(c *fiber.Ctx) error {
	id, err := idParam(c)
	if err != nil {
		return err
	}
	var in struct {
		Ref      string `json:"ref"`
		Identity string `json:"identity"`
	}
	if err := c.BodyParser(&in); err != nil || len(in.Ref) > 300 || strings.TrimSpace(in.Identity) == "" || len(in.Identity) > 512 {
		return errJSON(c, fiber.StatusBadRequest, "نمونهٔ معتبر Lightsail را انتخاب کنید")
	}
	job, err := a.Orch.QueueLightsailReconnect(id, in.Ref, in.Identity, source(c))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errJSON(c, fiber.StatusNotFound, "سرور پیدا نشد")
	}
	if err != nil {
		return errJSON(c, fiber.StatusConflict, err.Error())
	}
	return c.Status(fiber.StatusAccepted).JSON(job)
}
