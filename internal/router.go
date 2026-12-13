package internal

import (
	"io/fs"
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/filesystem"

	"microserver/internal/controllers"
	"microserver/internal/models"
	"microserver/internal/services/orchestrator"
	"microserver/internal/version"
)

// Register mounts the JSON API under /api/v1 and the dashboard (the built SPA)
// everywhere else.
func Register(app *fiber.App, a *controllers.App, web fs.FS) {
	api := app.Group("/api/v1")
	api.Post("/auth/login", a.Login)
	api.Post("/auth/logout", a.Logout)
	api.Get("/healthz", func(c *fiber.Ctx) error { return c.JSON(fiber.Map{"ok": true}) })
	api.Post("/backup/status", a.BackupRestoreStatus)
	api.Get("/version", func(c *fiber.Ctx) error { return c.JSON(version.Get()) })

	api.Post("/connection-probes/work", a.PollConnectionProbe)
	api.Post("/connection-probes/results", a.FinishConnectionProbe)
	api.Get("/connection-probes/verify/:nonce", a.VerifyConnectionProbe)

	exists := func(id uint) bool {
		var n int64
		a.DB.Model(&models.AdminUser{}).Where("id = ?", id).Count(&n)
		return n > 0
	}
	p := api.Group("", a.Auth.Required(exists))

	p.Get("/auth/me", a.Me)
	p.Post("/auth/password", a.ChangePassword)
	p.Get("/meta", a.Meta)
	p.Get("/meta/xui-releases", a.XUIReleases)
	p.Get("/meta/xray-releases", a.XrayReleases)
	p.Get("/dashboard", a.Dashboard)
	p.Get("/events", a.Events)
	// Panel self-update: everything is forwarded to the updater sidecar.
	p.All("/update/*", a.UpdaterProxy)

	p.Get("/providers/types", a.ProviderTypes)
	p.Get("/providers", a.ListProviders)
	p.Post("/providers", a.CreateProvider)
	p.Put("/providers/:id", a.UpdateProvider)
	p.Delete("/providers/:id", a.DeleteProvider)
	p.Post("/providers/:id/test", a.TestProvider)
	p.Get("/providers/:id/regions", a.ProviderRegions)
	p.Get("/providers/:id/instances", a.ProviderInstances)
	p.Get("/providers/:id/lightsail-catalog", a.LightsailCatalog)
	p.Get("/providers/:id/lightsail-network-profile", a.LightsailNetworkProfile)
	p.Put("/providers/:id/lightsail-network-profile", a.SaveLightsailNetworkProfile)
	p.Get("/providers/:id/plans", a.ProviderPlans)
	p.Get("/providers/:id/images", a.ProviderImages)
	p.Get("/providers/:id/billing", a.ProviderBilling)

	p.Get("/servers", a.ListServers)
	p.Post("/servers", a.CreateServer)
	p.Post("/servers/attach-aws", a.AttachAWS)
	p.Post("/servers/ssh-probe", a.ProbeSSH)
	p.Post("/servers/attach-ssh", a.AttachSSH)
	p.Put("/servers/:id/ssh-credentials", a.UpdateAttachedSSH)
	p.Post("/servers/:id/ssh-resume", a.ResumeSSHSetup)
	p.Post("/servers/:id/aws-detach", a.DetachAWS)
	p.Get("/servers/:id/aws-ips", a.AWSIPs)
	p.Post("/servers/:id/aws-ips/release", a.ReleaseAWSIP)
	p.Post("/servers/:id/aws-rename", a.RenameAWS)
	p.Put("/servers/:id/aws-ssh", a.UpdateAWSSSH)
	p.Post("/servers/:id/lightsail-reconnect", a.ReconnectLightsail)
	p.Get("/servers/:id/lightsail-network", a.LightsailNetwork)
	p.Post("/servers/:id/lightsail-network/apply", a.ApplyLightsailNetwork)
	p.Post("/servers/:id/stop", a.AWSPower("stop"))
	p.Post("/servers/:id/start", a.AWSPower("start"))
	p.Post("/servers/:id/aws-resume", a.AWSPower("resume"))
	p.Post("/servers/bulk", a.BulkServerAction)
	p.Get("/servers/:id", a.GetServer)
	p.Put("/servers/:id", a.UpdateServer)
	p.Put("/servers/:id/ads-only", a.SetServerAdsOnly)
	p.Delete("/servers/:id", a.ServerAction(orchestrator.KindDelete))
	p.Post("/servers/:id/rotate", a.ServerAction(orchestrator.KindRotate))
	p.Post("/servers/:id/check", a.ServerAction(orchestrator.KindCheck))
	p.Post("/servers/:id/install", a.ServerAction(orchestrator.KindInstall))
	p.Post("/servers/:id/sync", a.ServerAction(orchestrator.KindSync))
	p.Post("/servers/:id/upload", a.ServerAction(orchestrator.KindUpload))
	p.Post("/servers/:id/unpublish", a.ServerAction(orchestrator.KindUnpublish))
	p.Post("/servers/:id/schedule-delete", a.ScheduleDelete)
	p.Delete("/servers/:id/schedule-delete", a.CancelScheduledDelete)
	p.Post("/servers/:id/xray-version", a.ServerAction(orchestrator.KindXrayVersion))
	p.Post("/servers/:id/panel-version", a.ServerAction(orchestrator.KindPanelVersion))
	p.Get("/servers/:id/links", a.ServerLinks)
	p.Post("/servers/:id/test-configs", a.TestServerConfigs)
	p.Get("/servers/:id/checks", a.ServerChecks)
	p.Get("/servers/:id/live", a.ServerLive)
	p.Get("/servers/:id/panel-access", a.ServerPanelAccess)
	p.Get("/servers/:id/inbounds", a.ServerInbounds)
	p.Get("/servers/:id/connection-quality", a.ServerConnectionQuality)
	p.Put("/servers/:id/connection-quality", a.SetServerConnectionMonitor)
	p.Put("/servers/:id/connection-quality/inbounds/:port", a.SetServerConnectionCredential)
	p.Post("/servers/:id/connection-quality/tests", a.RequestServerConnectionTests)
	p.Get("/connection-probes/devices", a.ListConnectionProbes)
	p.Post("/connection-probes/devices", a.CreateConnectionProbe)
	p.Delete("/connection-probes/devices/:id", a.DeleteConnectionProbe)
	p.Post("/servers/:id/stats", a.RefreshStats)
	p.Post("/servers/:id/replace", a.ReplaceServer)
	p.Post("/servers/:id/panel-access", a.ServerAction(orchestrator.KindPanelAccess))
	p.Post("/servers/:id/cert", a.ServerAction(orchestrator.KindCertPush))
	p.Post("/servers/:id/dns", a.ServerAction(orchestrator.KindDNSSync))
	p.Post("/servers/:id/ip-cert", a.ServerAction(orchestrator.KindIPCert))
	p.Post("/servers/:id/node-join", a.ServerAction(orchestrator.KindNodeJoin))
	p.Post("/servers/:id/node-leave", a.ServerAction(orchestrator.KindNodeLeave))
	p.Get("/nodes", a.NodesOverview)
	p.Post("/nodes/master", a.CreateMaster)
	p.Post("/nodes/sync", a.EnqueueGlobal(orchestrator.KindNodeSync))
	p.Get("/balancer-modes", a.ListModes)
	p.Post("/balancer-modes", a.CreateMode)
	p.Post("/balancer-modes/reorder", a.ReorderModes)
	p.Put("/balancer-modes/only", a.SetNodeOnly)
	p.Put("/balancer-modes/:id", a.UpdateMode)
	p.Delete("/balancer-modes/:id", a.DeleteMode)

	p.Get("/location-groups", a.ListLocationGroups)
	p.Post("/location-groups", a.CreateLocationGroup)
	p.Post("/location-groups/reorder", a.ReorderLocationGroups)
	p.Put("/location-groups/:id", a.UpdateLocationGroup)
	p.Delete("/location-groups/:id", a.DeleteLocationGroup)

	p.Get("/locations", a.ListLocations)
	p.Post("/locations", a.CreateLocation)
	p.Post("/locations/reorder", a.ReorderLocations)
	p.Put("/locations/:id", a.UpdateLocation)
	p.Get("/locations/:id/nearest", a.NearestRegions)
	p.Delete("/locations/:id", a.DeleteLocation)

	p.Get("/cloudflare", a.ListCloudflare)
	p.Post("/cloudflare", a.CreateCloudflare)
	p.Get("/cloudflare/certificates", a.ListCertificates)
	p.Put("/cloudflare/:id", a.UpdateCloudflare)
	p.Delete("/cloudflare/:id", a.DeleteCloudflare)
	p.Post("/cloudflare/:id/test", a.TestCloudflare)
	p.Get("/cloudflare/:id/zones", a.CloudflareZones)
	p.Post("/cloudflare/:id/certificate", a.IssueCertificate)
	p.Post("/cloudflare/:id/cdn", a.SetupZoneCDN)
	p.Get("/cdn-addons", a.ListCDNAddons)
	p.Post("/cdn-addons", a.CreateCDNAddon)
	p.Put("/cdn-addons/:id", a.UpdateCDNAddon)
	p.Delete("/cdn-addons/:id", a.DeleteCDNAddon)
	p.Post("/cdn-addons/:id/inbounds", a.CreateAddonInbound)
	p.Post("/cdn-addons/:id/sync", a.SyncCDNAddon)
	p.Get("/clean-ips", a.ListCleanIPs)
	p.Post("/clean-ips", a.AddCleanIPs)
	p.Post("/clean-ips/sync", a.SyncCleanIPs)
	p.Post("/clean-ips/check", a.CheckCleanIPs)
	p.Post("/clean-ips/check-cdn", a.CheckCleanIPsViaCDN)
	p.Post("/clean-ips/delete", a.DeleteCleanIPs)
	p.Post("/clean-ips/sources", a.AddCleanIPSource)
	p.Put("/clean-ips/sources/:id", a.UpdateCleanIPSource)
	p.Delete("/clean-ips/sources/:id", a.DeleteCleanIPSource)
	p.Put("/clean-ips/:id", a.UpdateCleanIP)
	p.Delete("/clean-ips/:id", a.DeleteCleanIP)

	p.Get("/ips", a.ListIPs)
	p.Delete("/ips/:id", a.ReleaseIP)
	p.Post("/ips/:id/unban", a.UnbanIP)

	p.Get("/checks", a.ListChecks)
	p.Post("/checks", a.RunCheck)
	p.Post("/checks/all", a.EnqueueGlobal(orchestrator.KindCheckAll))

	p.Get("/template", a.GetTemplate)
	p.Put("/template/xray", a.PutXrayTemplate)
	p.Post("/template/inbounds", a.CreateInbound)
	p.Put("/template/inbounds/:id", a.UpdateInbound)
	p.Put("/template/inbounds/:id/aws-upload", a.UpdateAWSInboundUpload)
	p.Delete("/template/inbounds/:id", a.DeleteInbound)
	p.Get("/template/inbounds/:id/links", a.InboundLinks)
	p.Get("/template/x25519", a.NewX25519)
	p.Get("/template/xray/base", a.XrayBase)
	p.Post("/template/outbounds/test", a.TestOutbounds)
	p.Post("/template/reality/scan", a.ScanReality)
	p.Post("/template/reality/scan-many", a.ScanRealityMany)
	p.Post("/template/sync", a.EnqueueGlobal(orchestrator.KindSyncAll))

	p.Get("/jobs", a.ListJobs)
	p.Get("/jobs/sync-control", a.GetSyncJobControl)
	p.Put("/jobs/sync-control", a.PutSyncJobControl)
	p.Get("/jobs/:id", a.GetJob)
	p.Post("/jobs/:id/cancel", a.CancelJob)

	p.Get("/settings", a.GetSettings)
	p.Put("/settings", a.PutSettings)
	p.Get("/smart-profiles", a.ListSmartProfiles)
	p.Post("/smart-profiles", a.CreateSmartProfile)
	p.Post("/smart-profiles/preview", a.PreviewSmartProfile)
	p.Post("/smart-profiles/sync", a.SyncSmart)
	p.Put("/smart-profiles/:id", a.UpdateSmartProfile)
	p.Delete("/smart-profiles/:id", a.DeleteSmartProfile)
	p.Get("/smart-profiles/:id/preview", a.PreviewSmartProfile)
	p.Get("/smart-uploads", a.ListSmartUploads)
	p.Get("/smart-rules", a.ListSmartRules)
	p.Post("/smart-rules", a.CreateSmartRule)
	p.Put("/smart-rules/:id", a.UpdateSmartRule)
	p.Delete("/smart-rules/:id", a.DeleteSmartRule)
	p.Get("/ads-servers", a.GetAdsServers)
	p.Put("/ads-servers", a.SaveAdsServers)
	p.Post("/ads-servers/preview", a.PreviewAdsServers)
	p.Post("/ads-servers/sync", a.SyncAdsServers)
	p.Get("/destinations", a.ListDestinations)
	p.Post("/destinations", a.CreateDestination)
	p.Put("/destinations/:id", a.UpdateDestination)
	p.Delete("/destinations/:id", a.DeleteDestination)
	p.Post("/destinations/:id/test", a.TestDestination)
	p.Post("/settings/test/telegram", a.TestTelegramHandler)
	p.Post("/destination/upload", a.UploadConfigs)
	p.Post("/backup/export", a.ExportBackup)
	p.Get("/backup/credentials", a.BackupCredentialGroups)
	p.Post("/backup/credentials", a.ExportBackupCredentials)
	p.Post("/backup/inspect", a.InspectBackup)
	p.Post("/backup/import", a.ImportBackup)
	p.Post("/backup/telegram", a.SendBackupTelegram)

	p.Get("/sub", a.GetSub)
	p.Post("/sub/token", a.RenewSubToken)
	p.Get("/geo/report", a.GeoReport)
	p.Post("/geo/update", a.UpdateGeoIP)

	api.Use(func(c *fiber.Ctx) error {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "not found"})
	})

	// The all-servers subscription, public but behind its secret token.
	app.Get("/sub/:token", a.Sub)

	// The SPA: real files are served as-is; every other path falls back to
	// index.html so client-side routes survive a reload.
	app.Use(filesystem.New(filesystem.Config{
		Root:         http.FS(web),
		Index:        "index.html",
		NotFoundFile: "index.html",
		MaxAge:       0,
		Next: func(c *fiber.Ctx) bool {
			return strings.HasPrefix(c.Path(), "/api/")
		},
	}))
}
