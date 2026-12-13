package controllers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"microserver/internal/models"
	"microserver/internal/services/cleanip"
	"microserver/internal/services/orchestrator"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
)

func (a *App) server(c *fiber.Ctx) (*models.Server, error) {
	id, err := idParam(c)
	if err != nil {
		return nil, err
	}
	var s models.Server
	if err := a.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return nil, fiber.NewError(fiber.StatusNotFound, "server not found")
	}
	return &s, nil
}

func (a *App) ListServers(c *fiber.Ctx) error {
	q := a.DB.Preload("ProviderAccount").Order("id desc")
	if c.Query("all") != "1" {
		q = q.Where("status <> ?", models.ServerDeleted)
	}
	if st := c.Query("status"); st != "" {
		q = q.Where("status = ?", st)
	}
	var list []models.Server
	if err := q.Find(&list).Error; err != nil {
		return err
	}
	return c.JSON(list)
}

func (a *App) GetServer(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	return c.JSON(s)
}

func (a *App) CreateServer(c *fiber.Ctx) error {
	if c.Query("auto") == "1" {
		return a.createServerAuto(c)
	}
	var p orchestrator.ProvisionParams
	if err := c.BodyParser(&p); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	if err := checkFamily(c, p.IPFamily); err != nil {
		return err
	}
	var acc models.ProviderAccount
	if err := a.DB.First(&acc, p.AccountID).Error; err != nil {
		return errJSON(c, fiber.StatusBadRequest, "provider account not found")
	}
	if !acc.Enabled {
		return errJSON(c, fiber.StatusBadRequest, "این حساب غیرفعال است")
	}
	count := c.QueryInt("count", 1)
	if count < 1 || count > 10 {
		return errJSON(c, fiber.StatusBadRequest, "count must be 1-10")
	}
	if acc.Type == "aws_lightsail" {
		ctx, cancel := context.WithTimeout(c.UserContext(), 30*time.Second)
		defer cancel()
		jobs, err := a.Orch.QueueLightsailProvision(ctx, &acc, p, count, source(c))
		if err != nil {
			switch {
			case errors.Is(err, orchestrator.ErrLightsailSelection):
				return errJSON(c, fiber.StatusBadRequest, err.Error())
			case errors.Is(err, orchestrator.ErrLightsailNameInUse), errors.Is(err, orchestrator.ErrLightsailNetworkUnavailable):
				return errJSON(c, fiber.StatusConflict, err.Error())
			default:
				return errJSON(c, fiber.StatusBadGateway, err.Error())
			}
		}
		return c.Status(fiber.StatusAccepted).JSON(jobs)
	}
	if providers.IsAWS(acc.Type) {
		return errJSON(c, fiber.StatusBadRequest, providers.ErrAWSAttachOnly.Error())
	}
	var out []*models.Job
	for i := 0; i < count; i++ {
		pp := p
		if count > 1 && p.Name != "" {
			pp.Name = p.Name + "-" + string(rune('a'+i))
		}
		j, err := a.Engine.Enqueue(orchestrator.KindProvision, nil, pp, source(c))
		if err != nil {
			return err
		}
		out = append(out, j)
	}
	return c.Status(fiber.StatusAccepted).JSON(out)
}

// ServerAction queues one of the per-server jobs.
func (a *App) ServerAction(kind string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		s, err := a.server(c)
		if err != nil {
			return err
		}
		if s.Status == models.ServerDeleted {
			return errJSON(c, fiber.StatusConflict, "server is deleted")
		}
		if err := sshServerAction(s, kind); err != nil {
			return errJSON(c, fiber.StatusConflict, err.Error())
		}
		if s.IsAWS() {
			switch kind {
			case orchestrator.KindRotate:
				j, err := a.Orch.QueueAWSPower(s, "rotate", source(c))
				if err != nil {
					return errJSON(c, fiber.StatusConflict, err.Error())
				}
				return c.Status(fiber.StatusAccepted).JSON(j)
			case orchestrator.KindDelete:
				return errJSON(c, fiber.StatusConflict, orchestrator.ErrAWSDeleteProtected.Error())
			case orchestrator.KindInstall, orchestrator.KindPanelVersion:
				return errJSON(c, fiber.StatusConflict, providers.ErrAWSAttachOnly.Error())
			}
			if s.Status != models.ServerActive && s.Status != models.ServerFiltered {
				return errJSON(c, fiber.StatusConflict, "AWS panel is suspended")
			}
		}
		if kind == orchestrator.KindDelete {
			j, err := a.Orch.DeleteServer(s.ID, source(c))
			if err != nil {
				return err
			}
			return c.Status(fiber.StatusAccepted).JSON(j)
		}
		var params map[string]any
		if len(c.Body()) > 0 {
			if err := c.BodyParser(&params); err != nil {
				return errJSON(c, fiber.StatusBadRequest, "invalid body")
			}
		}
		if params == nil {
			params = map[string]any{}
		}
		j, err := a.Engine.Enqueue(kind, &s.ID, params, source(c))
		if err != nil {
			return err
		}
		return c.Status(fiber.StatusAccepted).JSON(j)
	}
}

// UpdateServer edits the fields an operator may change by hand.
func (a *App) UpdateServer(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var in struct {
		Name         *string `json:"name"`
		Country      *string `json:"country"`
		WantPanelVer *string `json:"want_panel_version"`
		WantXrayVer  *string `json:"want_xray_version"`
		TrafficLimit *int    `json:"traffic_limit_gb"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	if in.Name != nil {
		if s.IsAWS() && *in.Name != s.Name {
			return errJSON(c, fiber.StatusConflict, "برای تغییر نام AWS از مسیر aws-rename استفاده کنید")
		}
		s.Name = *in.Name
	}
	if in.Country != nil {
		s.Country = *in.Country
	}
	if in.WantPanelVer != nil {
		s.WantPanelVer = *in.WantPanelVer
	}
	if in.WantXrayVer != nil {
		s.WantXrayVer = *in.WantXrayVer
	}
	if in.TrafficLimit != nil && *in.TrafficLimit >= 0 {
		s.TrafficLimitGB = *in.TrafficLimit
	}
	if err := a.DB.Model(s).Select("name", "country", "want_panel_ver", "want_xray_ver", "traffic_limit_gb").Updates(s).Error; err != nil {
		return err
	}
	// Smart config names and countries come from the server's.
	a.Orch.QueueAdsSync()
	a.Orch.QueueSmartSync(false)
	return c.JSON(s)
}

func (a *App) ServerLinks(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.IsAWS() && (s.Status != models.ServerActive && s.Status != models.ServerFiltered) {
		return errJSON(c, fiber.StatusConflict, "AWS panel is suspended")
	}
	if s.IsAWS() {
		c.Set(fiber.HeaderCacheControl, "no-store")
		if s.XUIPort == 0 {
			return errJSON(c, fiber.StatusConflict, "راه‌اندازی 3x-ui هنوز کامل نشده است")
		}
		ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Second)
		defer cancel()
		links, clean, warning, err := a.Orch.AWSConfigLinks(ctx, s)
		if err != nil {
			return errJSON(c, fiber.StatusBadGateway, err.Error())
		}
		resp := fiber.Map{"links": links, "clean_links": clean}
		if warning != nil {
			resp["warning"] = warning.Error()
		}
		return c.JSON(resp)
	}
	snap, err := orchestrator.LoadSnapshot(a.DB)
	if err != nil {
		return err
	}
	links, lerr := orchestrator.Links(snap.For(s), orchestrator.LinkHost(s))
	clean, cerr := a.Orch.ServerCleanLinks(snap, s)
	resp := fiber.Map{"links": links, "clean_links": clean}
	if err := errors.Join(lerr, cerr); err != nil {
		resp["warning"] = err.Error()
	}
	return c.JSON(resp)
}

// TestServerConfigs runs every client config of a server from the server
// itself (direct ones on 127.0.0.1, CDN ones really through Cloudflare by
// the orange name and two clean IPs) and reports OK/FAIL per config.
func (a *App) TestServerConfigs(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.IsAWS() && (s.Status != models.ServerActive && s.Status != models.ServerFiltered) {
		return errJSON(c, fiber.StatusConflict, "AWS panel is suspended")
	}
	if s.XUIPort == 0 {
		return errJSON(c, fiber.StatusBadRequest, "3x-ui روی این سرور نصب نیست")
	}
	if s.IsAWS() {
		ctx, cancel := context.WithTimeout(c.UserContext(), 90*time.Second)
		defer cancel()
		results, err := a.Orch.TestAWSConfigs(ctx, s)
		if err != nil {
			return errJSON(c, fiber.StatusBadGateway, err.Error())
		}
		return c.JSON(results)
	}
	snap, err := orchestrator.LoadSnapshot(a.DB)
	if err != nil {
		return err
	}
	ns := snap.For(s)
	if ns.CDNHost != "" {
		ns.Clean, _ = cleanip.Pick(a.DB, 2)
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 90*time.Second)
	defer cancel()
	remote, _, err := a.Orch.RemoteFor(ctx, s)
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	defer remote.Close()
	res, err := orchestrator.TestConfigs(ctx, remote, ns, s)
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return c.JSON(res)
}

func (a *App) ServerChecks(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var runs []models.CheckRun
	if err := a.DB.Preload("Probes").Where("server_id = ?", s.ID).Order("id desc").Limit(c.QueryInt("limit", 20)).Find(&runs).Error; err != nil {
		return err
	}
	return c.JSON(runs)
}

// ServerLive reads the panel's status and installable xray versions over SSH.
func (a *App) ServerLive(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.IsAWS() && (s.Status != models.ServerActive && s.Status != models.ServerFiltered) {
		return errJSON(c, fiber.StatusConflict, "AWS panel is suspended")
	}
	if s.XUIPort == 0 || s.IPv4 == "" {
		return errJSON(c, fiber.StatusConflict, "3x-ui is not installed")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 40*time.Second)
	defer cancel()
	remote, panel, err := a.Orch.RemoteFor(ctx, s)
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	defer remote.Close()
	st, err := panel.Status(ctx)
	if err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	versions, verr := panel.XrayVersions(ctx)
	resp := fiber.Map{"status": st, "xray_versions": versions}
	if verr != nil {
		resp["xray_versions_error"] = verr.Error()
	}
	return c.JSON(resp)
}

// ServerPanelAccess returns the 3x-ui login: a direct browser URL when the
// panel listens publicly, else the SSH tunnel to reach it.
func (a *App) ServerPanelAccess(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.IsAWS() && (s.Status != models.ServerActive && s.Status != models.ServerFiltered) {
		return errJSON(c, fiber.StatusConflict, "AWS panel is suspended")
	}
	out := fiber.Map{
		"username": s.XUIUsername, "password": string(s.XUIPassword),
		"port": s.XUIPort, "base_path": s.XUIBasePath, "public": s.XUIPublic,
	}
	if s.XUIPublic {
		out["url"] = orchestrator.PanelURL(s)
	} else {
		user, keyFile, scheme := "root", "data/id_ed25519", "http"
		if s.IsAWS() {
			user, keyFile, scheme = s.SSHUser, "/path/to/your-aws-key.pem", s.XUIScheme
		}
		out["tunnel"] = "ssh -i " + keyFile + " -L 2053:127.0.0.1:" + strconv.Itoa(s.XUIPort) + " " + user + "@" + s.IPv4
		out["url"] = scheme + "://127.0.0.1:2053/" + strings.Trim(s.XUIBasePath, "/") + "/"
	}
	return c.JSON(out)
}

// createServerAuto queues one placement job that walks the location priority
// list and keeps count healthy servers.
func (a *App) createServerAuto(c *fiber.Ctx) error {
	var p orchestrator.AutoParams
	if err := c.BodyParser(&p); err != nil {
		return errJSON(c, fiber.StatusBadRequest, "invalid body")
	}
	if err := checkFamily(c, p.IPFamily); err != nil {
		return err
	}
	if p.Count < 1 || p.Count > 20 {
		return errJSON(c, fiber.StatusBadRequest, "count must be 1-20")
	}
	if p.TargetAccountID != 0 {
		// Nearest region of another provider: the source location may be
		// disabled, it only says where.
		var src models.Location
		if err := a.DB.First(&src, p.SourceLocationID).Error; err != nil {
			return errJSON(c, fiber.StatusBadRequest, "لوکیشن مبدا پیدا نشد")
		}
		var acc models.ProviderAccount
		if err := a.DB.First(&acc, p.TargetAccountID).Error; err != nil {
			return errJSON(c, fiber.StatusBadRequest, "provider account not found")
		}
		if err := orchestrator.CheckTarget(&acc); err != nil {
			return errJSON(c, fiber.StatusBadRequest, err.Error())
		}
	} else if p.GroupID != 0 {
		p.SourceLocationID = 0
		var g models.LocationGroup
		if err := a.DB.First(&g, p.GroupID).Error; err != nil {
			return errJSON(c, fiber.StatusBadRequest, "بسته لوکیشن پیدا نشد")
		}
		if !g.Enabled {
			return errJSON(c, fiber.StatusBadRequest, "بسته لوکیشن غیرفعال است")
		}
		locs, err := a.Orch.GroupLocations(&g)
		if err != nil {
			return err
		}
		if len(locs) == 0 {
			return errJSON(c, fiber.StatusBadRequest, "این بسته هیچ لوکیشن فعالی ندارد")
		}
		if p.Count > len(locs) {
			return errJSON(c, fiber.StatusBadRequest, fmt.Sprintf("این بسته %d لوکیشن فعال دارد؛ تعداد حداکثر %d است", len(locs), len(locs)))
		}
	} else {
		p.SourceLocationID = 0
		var n int64
		a.DB.Model(&models.Location{}).Where("enabled = ?", true).Count(&n)
		if n == 0 {
			return errJSON(c, fiber.StatusBadRequest, "ابتدا در صفحه لوکیشن‌ها حداقل یک لوکیشن فعال اضافه کنید")
		}
	}
	j, err := a.Engine.Enqueue(orchestrator.KindProvisionAuto, nil, p, source(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON([]*models.Job{j})
}

// ServerInbounds returns the latest per-inbound traffic and online users.
func (a *App) ServerInbounds(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var rows []models.InboundStat
	a.DB.Where("server_id = ?", s.ID).Order("port").Find(&rows)
	return c.JSON(fiber.Map{"inbounds": rows, "limit_bytes": a.Orch.TrafficLimit(s), "server": s})
}

// RefreshStats reads one panel's traffic right now.
func (a *App) RefreshStats(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.XUIPort == 0 {
		return errJSON(c, fiber.StatusConflict, "3x-ui is not installed")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 60*time.Second)
	defer cancel()
	if err := a.Orch.CollectStats(ctx, s); err != nil {
		return errJSON(c, fiber.StatusBadGateway, err.Error())
	}
	return a.ServerInbounds(c)
}

// ReplaceServer builds a fresh server for this one (same location first,
// then the priority list), moves its configs in vpn-pannel and deletes it.
func (a *App) ReplaceServer(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return errJSON(c, fiber.StatusConflict, "server is deleted")
	}
	j, err := a.Orch.QueueReplace(s, "manual (panel)", source(c))
	if err != nil {
		return errJSON(c, fiber.StatusConflict, err.Error())
	}
	return c.Status(fiber.StatusAccepted).JSON(j)
}

func (a *App) SetServerAdsOnly(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.BodyParser(&in); err != nil || in.Enabled == nil {
		return errJSON(c, fiber.StatusBadRequest, "وضعیت فقط ادز را مشخص کنید")
	}
	j, err := a.Orch.QueueServerAdsOnly(s.ID, *in.Enabled, source(c))
	if errors.Is(err, orchestrator.ErrServerAdsOnlyConflict) {
		return errJSON(c, fiber.StatusConflict, err.Error())
	}
	if err != nil {
		return err
	}
	if j == nil {
		return c.SendStatus(fiber.StatusNoContent)
	}
	return c.Status(fiber.StatusAccepted).JSON(j)
}

// scheduledDeleteDelay is how long after "remove from panels and delete"
// the server itself is deleted (server.delete_delay_min, at least a minute).
func (a *App) scheduledDeleteDelay() time.Duration {
	m := a.Settings.Int(settings.ServerDeleteDelayMin)
	if m < 1 {
		m = 1
	}
	return time.Duration(m) * time.Minute
}

// ScheduleDelete removes the server's configs from vpn-pannel now and
// deletes the server after scheduledDeleteDelay.
func (a *App) ScheduleDelete(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return errJSON(c, fiber.StatusConflict, "server is deleted")
	}
	if s.IsAWS() {
		return errJSON(c, fiber.StatusConflict, orchestrator.ErrAWSDeleteProtected.Error())
	}
	if s.DeleteAt != nil {
		return errJSON(c, fiber.StatusConflict, "a deletion is already scheduled")
	}
	j, err := a.Orch.ScheduleDelete(s.ID, a.scheduledDeleteDelay(), source(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON(j)
}

// CancelScheduledDelete drops a scheduled deletion.
func (a *App) CancelScheduledDelete(c *fiber.Ctx) error {
	s, err := a.server(c)
	if err != nil {
		return err
	}
	if s.DeleteAt == nil {
		return errJSON(c, fiber.StatusConflict, "no deletion is scheduled")
	}
	if err := a.Orch.CancelScheduledDelete(s.ID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// checkFamily accepts "", "v4" or "v6" as a requested IP family.
func checkFamily(c *fiber.Ctx, f string) error {
	switch f {
	case "", models.FamilyV4, models.FamilyV6:
		return nil
	}
	return errJSON(c, fiber.StatusBadRequest, "ip_family must be v4 or v6")
}
