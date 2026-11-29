package controllers

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/models"
	"microserver/internal/services/connectionquality"
	"microserver/internal/services/settings"
)

func (a *App) ServerConnectionQuality(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	windows := map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour, "7d": connectionquality.Retention}
	window, ok := windows[c.Query("window", "24h")]
	if !ok {
		return errJSON(c, fiber.StatusBadRequest, "invalid observation window")
	}
	report, err := (connectionquality.Store{DB: a.DB}).Report(s, window, time.Now().UTC(), connectionquality.QualityPolicy{
		Enabled: a.Settings.Bool(settings.QualityEnabled), MinSamples: a.Settings.Int(settings.QualityMinConns),
		MinKbps: a.Settings.Int(settings.QualityMinKbps), MaxRetransPct: a.Settings.Int(settings.QualityMaxRetrans),
	})
	if err != nil {
		return err
	}
	return c.JSON(report)
}

func (a *App) SetServerConnectionMonitor(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.BodyParser(&in); err != nil || in.Enabled == nil {
		return errJSON(c, fiber.StatusBadRequest, "enabled is required")
	}
	if *in.Enabled && !connectionquality.Serving(s) {
		return errJSON(c, fiber.StatusConflict, "the server does not serve client connections")
	}
	if err := (connectionquality.Store{DB: a.DB}).SetEnabled(s.ID, *in.Enabled); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (a *App) SetServerConnectionCredential(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(c.Params("port"))
	if err != nil || port < 1 || port > 65535 {
		return errJSON(c, fiber.StatusBadRequest, "invalid inbound port")
	}
	var in struct {
		Email *string `json:"email"`
	}
	if err := c.BodyParser(&in); err != nil || in.Email == nil {
		return errJSON(c, fiber.StatusBadRequest, "email is required")
	}
	email := strings.TrimSpace(*in.Email)
	if len(email) > 128 || strings.ContainsAny(email, " \t\r\n") || email != "" && email == s.PanelClient {
		return errJSON(c, fiber.StatusBadRequest, "use a dedicated probe account in 3x-ui")
	}
	store := connectionquality.Store{DB: a.DB}
	if email != "" {
		ok, err := store.HasRoute(s, port)
		if err != nil {
			return err
		}
		if !ok || !connectionquality.Serving(s) {
			return errJSON(c, fiber.StatusConflict, "the inbound is not available")
		}
	}
	if err := store.SetCredential(s.ID, port, email); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (a *App) RequestServerConnectionTests(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	store := connectionquality.Store{DB: a.DB}
	ok, err := store.CanRequest(s)
	if err != nil {
		return err
	}
	if !ok {
		return errJSON(c, fiber.StatusConflict, "no configuration has a verified test account")
	}
	if err := store.Request(s.ID, time.Now().UTC()); err != nil {
		if errors.Is(err, connectionquality.ErrCooldown) {
			return errJSON(c, fiber.StatusTooManyRequests, "wait one minute before requesting another test")
		}
		return err
	}
	return c.SendStatus(fiber.StatusAccepted)
}

func (a *App) ListConnectionProbes(c *fiber.Ctx) error {
	probes, err := (connectionquality.Store{DB: a.DB}).Probes()
	if err != nil {
		return err
	}
	return c.JSON(probes)
}

func (a *App) CreateConnectionProbe(c *fiber.Ctx) error {
	var in struct {
		ASN  uint   `json:"asn"`
		Name string `json:"name"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid probe details")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.ASN == 0 || uint64(in.ASN) > 4294967295 || in.Name == "" || len(in.Name) > 128 {
		return errJSON(c, fiber.StatusBadRequest, "valid name and ASN are required")
	}
	p, token, err := (connectionquality.Store{DB: a.DB}).CreateProbe(in.ASN, in.Name)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"probe": p, "token": token})
}

func (a *App) DeleteConnectionProbe(c *fiber.Ctx) error {
	id, err := idParam(c)
	if err != nil {
		return err
	}
	if err := (connectionquality.Store{DB: a.DB}).DeleteProbe(id); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (a *App) probeSource(c *fiber.Ctx) (netip.Addr, bool) {
	addr, _ := netip.ParseAddr(c.Context().RemoteIP().String())
	var trusted []netip.Prefix
	if a.Cfg != nil {
		trusted = a.Cfg.ConnectionProbeTrustedProxies
	}
	return connectionProbePeer(addr.Unmap(), c.Context().IsTLS(), c.Get("X-Forwarded-For"), c.Get("X-Forwarded-Proto"), trusted)
}

// Trust forwarding information only from a configured immediate peer. Walk
// the chain from the right so clients cannot select their ASN by prepending
// an address to X-Forwarded-For.
func connectionProbePeer(addr netip.Addr, tls bool, forwarded, proto string, proxies []netip.Prefix) (netip.Addr, bool) {
	isTrusted := func(ip netip.Addr) bool {
		for _, prefix := range proxies {
			if prefix.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !isTrusted(addr) {
		return addr, tls
	}
	if !tls && !strings.EqualFold(strings.TrimSpace(proto), "https") {
		return netip.Addr{}, false
	}
	chain := strings.Split(forwarded, ",")
	for i := len(chain) - 1; i >= 0; i-- {
		ip, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
		if err != nil {
			return netip.Addr{}, true
		}
		ip = ip.Unmap()
		if !isTrusted(ip) {
			return ip, true
		}
	}
	return netip.Addr{}, true
}

func (a *App) authorizedConnectionProbe(c *fiber.Ctx) (*models.ConnectionProbe, string, error) {
	c.Set(fiber.HeaderCacheControl, "no-store")
	ip, secure := a.probeSource(c)
	if !secure {
		return nil, "", fiber.NewError(fiber.StatusForbidden, "probe API requires HTTPS")
	}
	token, _ := strings.CutPrefix(c.Get(fiber.HeaderAuthorization), "Bearer ")
	p, err := (connectionquality.Store{DB: a.DB}).Authenticate(token)
	if errors.Is(err, connectionquality.ErrUnauthorized) {
		return nil, "", fiber.NewError(fiber.StatusUnauthorized, "invalid probe token")
	}
	if err != nil {
		return nil, "", err
	}
	if a.Geo == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return nil, "", fiber.NewError(fiber.StatusForbidden, "probe source ASN could not be verified")
	}
	g, ok := a.Geo.Lookup(ip.String())
	if !ok || g.ASN != p.ASN {
		return nil, "", fiber.NewError(fiber.StatusForbidden, "probe source ASN does not match registration")
	}
	return p, g.ISP, nil
}

func (a *App) PollConnectionProbe(c *fiber.Ctx) error {
	p, isp, err := a.authorizedConnectionProbe(c)
	if err != nil {
		return err
	}
	work, err := (connectionquality.Store{DB: a.DB}).Poll(p, isp, time.Now().UTC())
	if err != nil {
		return err
	}
	if work == nil {
		return c.SendStatus(fiber.StatusNoContent)
	}
	return c.JSON(work)
}

func (a *App) FinishConnectionProbe(c *fiber.Ctx) error {
	p, _, err := a.authorizedConnectionProbe(c)
	if err != nil {
		return err
	}
	var r connectionquality.Result
	if len(c.Body()) > 4096 || c.BodyParser(&r) != nil || !r.Valid() {
		return errJSON(c, fiber.StatusBadRequest, "invalid probe result")
	}
	if err := (connectionquality.Store{DB: a.DB}).Finish(p, r, time.Now().UTC()); err != nil {
		if errors.Is(err, connectionquality.ErrLease) {
			return errJSON(c, fiber.StatusNotFound, "test lease not found")
		}
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (a *App) VerifyConnectionProbe(c *fiber.Ctx) error {
	_, secure := a.probeSource(c)
	nonce := c.Params("nonce")
	if !secure || !connectionquality.ValidNonce(nonce) {
		return c.SendStatus(fiber.StatusNotFound)
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	c.Type("txt")
	return c.SendString(nonce)
}
