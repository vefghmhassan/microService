package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/providers"
	"microserver/internal/services/secret"
	"microserver/internal/services/settings"
)

type providerView struct {
	models.ProviderAccount
	Credentials  map[string]string      `json:"credentials"`
	Capabilities providers.Capabilities `json:"capabilities"`
	ServerCount  int64                  `json:"server_count"`
}

func descriptor(typ string) (providers.Descriptor, bool) {
	for _, d := range providers.Descriptors() {
		if d.Type == typ {
			return d, true
		}
	}
	return providers.Descriptor{}, false
}

// maskedCreds shows non-secret credential fields and masks secret ones.
func maskedCreds(acc *models.ProviderAccount) map[string]string {
	out := map[string]string{}
	var raw map[string]string
	_ = json.Unmarshal([]byte(acc.Credentials), &raw)
	d, _ := descriptor(acc.Type)
	for _, f := range d.Fields {
		v := raw[f.Key]
		if f.Secret && v != "" {
			v = settings.Mask
		}
		out[f.Key] = v
	}
	return out
}

func (a *App) view(acc *models.ProviderAccount) providerView {
	v := providerView{ProviderAccount: *acc, Credentials: maskedCreds(acc)}
	if d, ok := descriptor(acc.Type); ok {
		v.Capabilities = d.Capabilities
	}
	if acc.Type == "aws_lightsail" && acc.LightsailStaticIPRotation {
		v.Capabilities.RotateMethod = providers.RotateLightsailStaticIP
	}
	a.DB.Model(&models.Server{}).Where("provider_account_id = ? AND status <> ?", acc.ID, models.ServerDeleted).Count(&v.ServerCount)
	return v
}

func (a *App) ProviderTypes(c *fiber.Ctx) error {
	return c.JSON(providers.Descriptors())
}

func (a *App) ListProviders(c *fiber.Ctx) error {
	var accs []models.ProviderAccount
	if err := a.DB.Order("id").Find(&accs).Error; err != nil {
		return err
	}
	out := make([]providerView, 0, len(accs))
	for i := range accs {
		out = append(out, a.view(&accs[i]))
	}
	return c.JSON(out)
}

type providerInput struct {
	Name                      string            `json:"name"`
	Type                      string            `json:"type"`
	Credentials               map[string]string `json:"credentials"`
	DefaultRegion             string            `json:"default_region"`
	DefaultPlan               string            `json:"default_plan"`
	DefaultImage              string            `json:"default_image"`
	Country                   string            `json:"country"`
	Enabled                   *bool             `json:"enabled"`
	LightsailStaticIPRotation *bool             `json:"lightsail_static_ip_rotation"`
}

func (a *App) saveProvider(c *fiber.Ctx, acc *models.ProviderAccount) error {
	var in providerInput
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	if acc.ID == 0 {
		if _, ok := descriptor(in.Type); !ok {
			return errJSON(c, fiber.StatusBadRequest, "unknown provider type")
		}
		acc.Type = in.Type
		acc.Enabled = true
	}
	if strings.TrimSpace(in.Name) != "" {
		acc.Name = strings.TrimSpace(in.Name)
	}
	if acc.Name == "" {
		return errJSON(c, fiber.StatusBadRequest, "name is required")
	}
	acc.DefaultRegion, acc.DefaultPlan, acc.DefaultImage = in.DefaultRegion, in.DefaultPlan, in.DefaultImage
	acc.Country = strings.ToUpper(strings.TrimSpace(in.Country))

	if in.Enabled != nil {
		acc.Enabled = *in.Enabled
	}
	if in.LightsailStaticIPRotation != nil {
		if acc.Type != "aws_lightsail" && *in.LightsailStaticIPRotation {
			return errJSON(c, fiber.StatusBadRequest, "تعویض Static IP فقط برای Lightsail در دسترس است")
		}
		acc.LightsailStaticIPRotation = *in.LightsailStaticIPRotation
	}

	// Merge credentials: a masked or empty secret keeps the stored value.
	creds := map[string]string{}
	_ = json.Unmarshal([]byte(acc.Credentials), &creds)
	for k, v := range in.Credentials {
		if v == settings.Mask || (v == "" && creds[k] != "" && !(providers.IsAWS(acc.Type) && k == "session_token")) {
			continue
		}
		creds[k] = strings.TrimSpace(v)
	}
	b, _ := json.Marshal(creds)
	// Only new or changed credentials are checked against the API: an account
	// whose token died must still be disabled, renamed or edited.
	var old map[string]string
	_ = json.Unmarshal([]byte(acc.Credentials), &old)
	oldB, _ := json.Marshal(old)
	changed := acc.ID == 0 || string(oldB) != string(b)
	acc.Credentials = secret.String(b)

	p, err := providers.New(acc.Type, json.RawMessage(b))
	if err != nil {
		return errJSON(c, fiber.StatusBadRequest, err.Error())
	}
	if changed {
		ctx, cancel := context.WithTimeout(c.UserContext(), 20*time.Second)
		defer cancel()
		if err := p.Validate(ctx); err != nil {
			return errJSON(c, fiber.StatusBadRequest, "اعتبارسنجی API ناموفق بود: "+err.Error())
		}
	}
	if providers.IsAWS(acc.Type) && acc.ID != 0 {
		if err := a.Orch.UpdateAWSAccount(acc); err != nil {
			if errors.Is(err, orchestrator.ErrAWSPurgePending) {
				return errJSON(c, fiber.StatusConflict, err.Error())
			}
			return err
		}
	} else if err := a.DB.Save(acc).Error; err != nil {
		return err
	}
	return c.JSON(a.view(acc))
}

func (a *App) CreateProvider(c *fiber.Ctx) error {
	return a.saveProvider(c, &models.ProviderAccount{})
}

func (a *App) UpdateProvider(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	return a.saveProvider(c, acc)
}

func (a *App) DeleteProvider(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	if providers.IsAWS(acc.Type) {
		var in struct {
			Confirm string `json:"confirm"`
		}
		if err := c.BodyParser(&in); err != nil {
			return errJSON(c, fiber.StatusBadRequest, "AWS account confirmation is required")
		}
		j, err := a.Orch.QueueAWSPurge(acc, in.Confirm, source(c))
		if err != nil {
			return errJSON(c, fiber.StatusConflict, err.Error())
		}
		return c.Status(fiber.StatusAccepted).JSON([]*models.Job{j})
	}
	// Disabled at once so placement stops using it; the job then removes
	// every server it built (provider, DNS, vpn-pannel) and the account.
	if err := a.DB.Model(acc).Update("enabled", false).Error; err != nil {
		return err
	}
	j, err := a.Engine.Enqueue(orchestrator.KindPurgeProvider, nil, orchestrator.PurgeParams{AccountID: acc.ID}, source(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON([]*models.Job{j})
}

func (a *App) account(c *fiber.Ctx) (*models.ProviderAccount, error) {
	id, err := idParam(c)
	if err != nil {
		return nil, err
	}
	var acc models.ProviderAccount
	if err := a.DB.First(&acc, id).Error; err != nil {
		return nil, fiber.NewError(fiber.StatusNotFound, "provider account not found")
	}
	return &acc, nil
}

func (a *App) providerFor(c *fiber.Ctx) (providers.Provider, error) {
	acc, err := a.account(c)
	if err != nil {
		return nil, err
	}
	p, err := providers.New(acc.Type, json.RawMessage(acc.Credentials))
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	return p, nil
}

func (a *App) TestProvider(c *fiber.Ctx) error {
	p, err := a.providerFor(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 20*time.Second)
	defer cancel()
	if err := p.Validate(ctx); err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (a *App) ProviderRegions(c *fiber.Ctx) error {
	p, err := a.providerFor(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	opts, err := p.Regions(ctx)
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(opts)
}

// billingView is what a provider card shows about cost. It is always sent with
// 200 so one account's failure never breaks the page.
type billingView struct {
	Supported bool `json:"supported"`
	*providers.Billing
	Error     string    `json:"error,omitempty"`
	FetchedAt time.Time `json:"fetched_at"`
}

const billingTTL = 10 * time.Minute

var (
	billingMu    sync.Mutex
	billingCache = map[uint]billingView{}
)

// billingScopeHint names the permission a refused billing read needs.
var billingScopeHint = map[string]string{
	"digitalocean": "توکن به دسترسی billing:read نیاز دارد",
	"linode":       "توکن به دسترسی account:read_only نیاز دارد",
	"ovh":          "consumer key به GET /cloud/project/*/usage/* و GET /me نیاز دارد",
	"xzone":        "کلید API به scope read نیاز دارد",
}

// ProviderBilling reports this month's spend and remaining credit, read-only.
// Results are cached for ten minutes; ?refresh=1 reads the provider again.
func (a *App) ProviderBilling(c *fiber.Ctx) error {
	acc, err := a.account(c)
	if err != nil {
		return err
	}
	if c.Query("refresh") != "1" {
		billingMu.Lock()
		v, ok := billingCache[acc.ID]
		billingMu.Unlock()
		if ok && time.Since(v.FetchedAt) < billingTTL {
			return c.JSON(v)
		}
	}
	v := billingView{FetchedAt: time.Now()}
	p, err := providers.New(acc.Type, json.RawMessage(acc.Credentials))
	if err != nil {
		v.Error = err.Error()
		return c.JSON(v)
	}
	br, ok := p.(providers.BillingReader)
	if !ok {
		return c.JSON(v)
	}
	v.Supported = true
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	b, err := br.Billing(ctx)
	if err != nil {
		v.Error = err.Error()
		var apiErr *providers.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == 401 || apiErr.Status == 403) && billingScopeHint[acc.Type] != "" {
			v.Error = billingScopeHint[acc.Type] + " — " + v.Error
		}
	} else {
		v.Billing = b
	}
	billingMu.Lock()
	billingCache[acc.ID] = v
	billingMu.Unlock()
	return c.JSON(v)
}

func (a *App) ProviderPlans(c *fiber.Ctx) error {
	p, err := a.providerFor(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	opts, err := p.Plans(ctx, c.Query("region"))
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(opts)
}

func (a *App) ProviderImages(c *fiber.Ctx) error {
	p, err := a.providerFor(c)
	if err != nil {
		return err
	}
	ovh, ok := p.(*providers.OVH)
	if !ok {
		return errJSON(c, fiber.StatusBadRequest, "an OVHcloud Public Cloud account is required")
	}
	region := strings.TrimSpace(c.Query("region"))
	if region == "" {
		return errJSON(c, fiber.StatusBadRequest, "region is required")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	defer cancel()
	images, err := ovh.Images(ctx, region)
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(images)
}
