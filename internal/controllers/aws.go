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

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/providers"
	"microserver/internal/services/secret"
)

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
	list, err := life.Existing(ctx, c.Query("region"))
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(list)
}

var awsSSHUser = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
var sshFingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

func (a *App) AttachAWS(c *fiber.Ctx) error {
	var in struct {
		AccountID          uint   `json:"account_id"`
		LocationID         uint   `json:"location_id"`
		Ref                string `json:"ref"`
		Identity           string `json:"identity"`
		Name               string `json:"name"`
		SSHUser            string `json:"ssh_user"`
		SSHKey             string `json:"ssh_private_key"`
		SSHHostFingerprint string `json:"ssh_host_fingerprint"`
		PanelURL           string `json:"panel_url"`
		Token              string `json:"panel_token"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	key := strings.TrimSpace(in.SSHKey)
	user := strings.TrimSpace(in.SSHUser)
	fingerprint := strings.TrimSpace(in.SSHHostFingerprint)
	if !awsSSHUser.MatchString(user) || !sshFingerprint.MatchString(fingerprint) {
		return errJSON(c, fiber.StatusBadRequest, "نام کاربر SSH و اثر انگشت SHA256 میزبان لازم‌اند")
	}
	if _, err := ssh.ParsePrivateKey([]byte(key)); err != nil || len(key) > 32768 {
		return errJSON(c, fiber.StatusBadRequest, "کلید خصوصی SSH نامعتبر است یا گذرواژه دارد")
	}
	panel, err := url.Parse(strings.TrimSpace(in.PanelURL))
	if err != nil || (panel.Scheme != "http" && panel.Scheme != "https") || panel.User != nil ||
		(panel.Hostname() != "127.0.0.1" && panel.Hostname() != "localhost") ||
		panel.RawQuery != "" || panel.Fragment != "" || len(panel.Path) > 64 {
		return errJSON(c, fiber.StatusBadRequest, "آدرس داخلی 3x-ui باید HTTP یا HTTPS روی localhost با پورت باشد")
	}
	port, err := strconv.Atoi(panel.Port())
	token := strings.TrimSpace(in.Token)
	if err != nil || port < 1 || port > 65535 || token == "" || len(token) > 4096 {
		return errJSON(c, fiber.StatusBadRequest, "پورت معتبر و توکن API پنل 3x-ui لازم‌اند")
	}
	s := &models.Server{
		Name: strings.TrimSpace(in.Name), ProviderAccountID: in.AccountID, ProviderRef: in.Ref,
		AWSIdentity: in.Identity, LocationID: in.LocationID, SSHUser: user, SSHPrivateKey: secret.String(key),
		SSHHostKey: fingerprint, XUIPort: port, XUIScheme: panel.Scheme,
		XUIBasePath: panel.Path, XUIToken: secret.String(token),
	}
	if len(s.Name) > 100 || s.ProviderAccountID == 0 || s.ProviderRef == "" || s.AWSIdentity == "" {
		return errJSON(c, fiber.StatusBadRequest, "حساب و Instance معتبر انتخاب کنید")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 45*time.Second)
	defer cancel()
	if err := a.Orch.AttachAWS(ctx, s); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || errors.Is(err, orchestrator.ErrAWSRegistered) {
			return errJSON(c, fiber.StatusConflict, "این Instance قبلاً به پنل وصل شده است")
		}
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	return c.Status(fiber.StatusCreated).JSON(s)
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
