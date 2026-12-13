// Package orchestrator implements the server lifecycle as background jobs:
// provision → check from Iran → install 3x-ui → apply the shared template →
// upload links to vpn-pannel, plus rotation, sync, upgrades and deletion.
package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/cloudflare"
	"microserver/internal/services/destination"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
	"microserver/internal/services/sshx"
	"microserver/internal/services/xui"
)

// Job kinds.
const (
	KindProvision     = "provision"
	KindRotate        = "rotate"
	KindCheck         = "check"
	KindInstall       = "install"
	KindSync          = "sync"
	KindSyncAll       = "sync_all"
	KindUpload        = "upload"
	KindDelete        = "delete"
	KindXrayVersion   = "xray_version"
	KindPanelVersion  = "panel_version"
	KindCheckAll      = "check_all"
	KindProvisionAuto = "provision_auto"
	KindPanelAccess   = "panel_access"
	KindCertPush      = "cert_push"
	KindDNSSync       = "dns_sync"
	KindPurgeProvider = "purge_provider"
	KindUnpublish     = "unpublish"
	KindAWSPower      = "aws_power"
	KindAWSDetach     = "aws_detach"
	KindAWSReleaseIP  = "aws_release_ip"
	KindAWSPublishAll = "aws_publish_all"
	KindAWSRename     = "aws_rename"
	KindSSHSetup      = "ssh_setup"

	KindLightsailNetwork = "lightsail_network"
)

// Remote is the SSH session the orchestrator needs; sshx.Client satisfies it
// and tests substitute a fake.
type Remote interface {
	Run(ctx context.Context, cmd string, logLine func(string)) (string, error)
	ReadFile(ctx context.Context, path string) (string, error)
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Close() error
}

// Panel is the 3x-ui API surface used here; *xui.Client satisfies it.
type Panel interface {
	ListInbounds(ctx context.Context) ([]xui.Inbound, error)
	Onlines(ctx context.Context) ([]string, error)
	DisableSubscription(ctx context.Context) (bool, error)
	RestartPanel(ctx context.Context) error
	AddInbound(ctx context.Context, in xui.Inbound) error
	UpdateInbound(ctx context.Context, id int, in xui.Inbound) error
	DeleteInbound(ctx context.Context, id int) error
	XraySetting(ctx context.Context) (map[string]any, error)
	UpdateXraySetting(ctx context.Context, setting map[string]any) error
	RestartXray(ctx context.Context) error
	XrayVersions(ctx context.Context) ([]string, error)
	InstallXray(ctx context.Context, version string) error
	Status(ctx context.Context) (*xui.Status, error)
}

type Orchestrator struct {
	DB       *gorm.DB
	Settings *settings.Store
	Key      *sshx.Keypair
	Engine   *jobs.Engine

	adsRun                sync.Mutex
	publicationMu         publicationMutex
	syncControlMu         sync.Mutex
	adsQueue              sync.Mutex
	awsQueueMu            sync.Mutex
	awsServerLocks        sync.Map
	awsConfigLocks        sync.Map
	awsRenameMu           sync.Mutex
	lightsailAccountLocks sync.Map
	nameMu                sync.Mutex // serialises panelBaseName number picks
	smart                 smartState
	nodes                 nodeState
	// idleSig is what the idle inbounds looked like at the last stats
	// round; a change rebuilds the configs that drop them.
	idleSig string

	// Seams, replaced in tests.
	Provider func(acc *models.ProviderAccount) (providers.Provider, error)
	Connect  func(ctx context.Context, s *models.Server) (Remote, string, error) // returns the host key seen
	PanelFor func(s *models.Server, r Remote) Panel
	Check    func(ctx context.Context, host string, port int) *checker.Result
	Dests    func() []NamedDest // every enabled vpn-pannel
	Notify   func(text string)
	// Alert is a notification about one server, shown with its action buttons.
	Alert func(s *models.Server, text string)
	// Geo resolves client addresses for the GeoIP report (nil = skip).
	Geo GeoLookup
	// CF is the Cloudflare record API of an account.
	CF func(acc *models.CloudflareAccount) DNSAPI
	// Certs issues zone certificates (nil = SSL is skipped).
	Certs CertSource
	// Master is the node API of the master 3x-ui panel; the returned func
	// releases the connection.
	Master func(ctx context.Context) (NodeAPI, func(), error)

	statsRounds sync.Map // server ID → buffered channel serialising stats reads
	accessLogOK sync.Map // server ID → access log verified on
	xrayKicks   sync.Map // server ID → *int restarts tried for a missing access log

	// SSHWait bounds how long a fresh server may take to accept SSH.
	SSHWait time.Duration
	// RetryDelay is the pause between reachability attempts.
	RetryDelay time.Duration
}

// Destination is the vpn-pannel client surface.
type Destination interface {
	Upload(ctx context.Context, in destination.UploadRequest) error
	ReplaceAddress(ctx context.Context, oldIP, newIP, country string) (*destination.ReplaceResult, error)
	SetActive(ctx context.Context, address string, active bool) error
	DeleteAddress(ctx context.Context, address string) error
}

// HostDestination is the optional by-SNI/Host surface of a destination,
// used for the CDN add-on's clean-IP configs.
type HostDestination interface {
	SetActiveHost(ctx context.Context, host string, active bool) error
	DeleteHost(ctx context.Context, host string) error
}

func New(db *gorm.DB, st *settings.Store, key *sshx.Keypair, engine *jobs.Engine) *Orchestrator {
	o := &Orchestrator{DB: db, Settings: st, Key: key, Engine: engine, SSHWait: 10 * time.Minute, RetryDelay: 20 * time.Second}
	o.Provider = func(acc *models.ProviderAccount) (providers.Provider, error) {
		return providers.New(acc.Type, json.RawMessage(acc.Credentials))
	}
	o.Connect = func(ctx context.Context, s *models.Server) (Remote, string, error) {
		if s.SSHAttached {
			return connectAttachedSSH(ctx, s)
		}
		if s.IsAWS() {
			var c *sshx.Client
			var err error
			if s.IsLightsail() && s.SSHUser == lightsailSSHUser && s.SSHPrivateKey == "" {
				c, err = sshx.DialManaged(ctx, s.IPv4, s.SSHUser, key, s.SSHHostKey, o.SSHWait)
			} else {
				c, err = sshx.DialImported(ctx, s.IPv4, s.SSHUser, string(s.SSHPrivateKey), s.SSHHostKey, o.SSHWait)
			}
			if err != nil {
				return nil, "", err
			}
			if s.SSHUser != "root" {
				return sudoRemote{Remote: c}, c.HostKey, nil
			}
			return c, c.HostKey, nil
		}
		c, err := sshx.DialRetry(ctx, s.IPv4, 22, key, s.SSHHostKey, o.SSHWait)
		if err != nil {
			return nil, "", err
		}
		return c, c.HostKey, nil
	}
	o.PanelFor = func(s *models.Server, r Remote) Panel {
		return xui.New(s.XUIScheme, "127.0.0.1", s.XUIPort, s.XUIBasePath, string(s.XUIToken), r.DialContext)
	}
	o.Check = o.defaultCheck
	o.CF = func(acc *models.CloudflareAccount) DNSAPI { return cloudflare.New(string(acc.Token)) }
	o.Dests = o.defaultDests
	o.Master = o.defaultMaster
	return o
}

// NewChecker builds a checker from the current settings.
func (o *Orchestrator) NewChecker() *checker.Checker {
	c := &checker.Checker{Policy: checker.Policy{
		MinOK: o.Settings.Int(settings.CheckMinOK), MinASN: o.Settings.Int(settings.CheckMinASN),
	}}
	for _, s := range o.Settings.List(settings.CheckSources) {
		switch s {
		case "checkhost":
			c.Sources = append(c.Sources, checker.NewCheckHost())
		case "checkhostcc":
			c.Sources = append(c.Sources, checker.NewCheckHostCC(o.Settings.Get(settings.CheckHostCCKey)))
		case "globalping":
			c.Sources = append(c.Sources, checker.NewGlobalping(o.Settings.Get(settings.GlobalpingToken), o.Settings.Int(settings.GlobalpingLimit)))
		case "atlas":
			c.Sources = append(c.Sources, checker.NewAtlas(o.Settings.Get(settings.AtlasKey), o.Settings.Int(settings.AtlasLimit)))
		}
	}
	return c
}

func (o *Orchestrator) defaultCheck(ctx context.Context, host string, port int) *checker.Result {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return o.NewChecker().Run(ctx, host, port)
}

// NamedDest is one enabled vpn-pannel with its per-panel upload options.
type NamedDest struct {
	ID   uint // models.Destination ID
	Name string
	// Ads lists one ads flag per upload: [false], [true], or both for a
	// panel that keeps a normal and an ads set of every server's configs.
	Ads []bool
	Destination
}

func (o *Orchestrator) defaultDests() []NamedDest {
	var rows []models.Destination
	o.DB.Where("enabled = ?", true).Order("id").Find(&rows)
	out := make([]NamedDest, 0, len(rows))
	for _, d := range rows {
		out = append(out, NamedDest{ID: d.ID, Name: d.Name, Ads: d.AdsValues(), Destination: destination.NewVPNPanel(d.URL, d.Email, string(d.Password))})
	}
	return out
}

// Register wires every job kind into the engine.
func (o *Orchestrator) Register() {
	o.Engine.SetPauseCheck(func(kind string) bool { return syncJobKinds[kind] && o.SyncJobsPaused() })
	o.Engine.Register(KindAdsSync, o.syncAds)
	o.Engine.Register(KindServerAdsOnly, o.syncServerAdsOnly)
	o.Engine.Register(KindProvision, o.provision)
	o.Engine.Register(KindRotate, o.rotate)
	o.Engine.Register(KindAWSPower, o.awsPower)
	o.Engine.Register(KindAWSDetach, o.awsDetach)
	o.Engine.Register(KindAWSReleaseIP, o.awsReleaseIP)
	o.Engine.Register(KindLightsailNetwork, o.lightsailNetworkJob)
	o.Engine.Register(KindAWSPublishAll, o.awsPublishAll)
	o.Engine.Register(KindAWSRename, o.awsRename)
	o.Engine.Register(KindSSHSetup, o.setupSSHServer)
	o.Engine.Register(KindCheck, o.check)
	o.Engine.Register(KindInstall, o.install)
	o.Engine.Register(KindSync, o.sync)
	o.Engine.Register(KindSyncAll, o.syncAll)
	o.Engine.Register(KindUpload, o.upload)
	o.Engine.Register(KindDelete, o.delete)
	o.Engine.Register(KindXrayVersion, o.xrayVersion)
	o.Engine.Register(KindPanelVersion, o.panelVersion)
	o.Engine.Register(KindCheckAll, o.checkAll)
	o.Engine.Register(KindProvisionAuto, o.provisionAuto)
	o.Engine.Register(KindPanelAccess, o.panelAccess)
	o.Engine.Register(KindCertPush, o.certPush)
	o.Engine.Register(KindDNSSync, o.dnsSync)
	o.Engine.Register(KindPurgeProvider, o.purgeProvider)
	o.Engine.Register(KindUnpublish, o.unpublish)
	o.Engine.Register(KindSmartSync, o.smartSync)
	o.Engine.Register(KindIPCert, o.ipCert)
	o.Engine.Register(KindNodeJoin, o.nodeJoinJob)
	o.Engine.Register(KindNodeLeave, o.nodeLeaveJob)
	o.Engine.Register(KindNodeSync, o.nodeSync)
	o.Engine.Register(KindNodeOnly, o.nodeOnly)
}

func serverEvent(s *models.Server) jobs.Event {
	return jobs.Event{Type: "server", ServerID: &s.ID, Data: s}
}

func (o *Orchestrator) notify(format string, args ...any) {
	if o.Notify != nil {
		o.Notify(fmt.Sprintf(format, args...))
	}
}

// ---- shared helpers ----

func (o *Orchestrator) loadServer(r *jobs.Run) (*models.Server, error) {
	if r.Job.ServerID == nil {
		return nil, errors.New("job has no server")
	}
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, *r.Job.ServerID).Error; err != nil {
		return nil, fmt.Errorf("server %d: %w", *r.Job.ServerID, err)
	}
	if isAWSServer(&s) && (s.Status == models.ServerDeleted || s.Status == models.ServerDeleting) {
		return nil, errors.New("AWS server is being removed or is already deleted")
	}
	if s.ProviderAccount == nil && !s.SSHAttached {
		return nil, errors.New("server has no provider account")
	}
	return &s, nil
}

func (o *Orchestrator) save(r *jobs.Run, s *models.Server, fields ...string) {
	if len(fields) == 0 {
		db := o.DB
		if s.SSHAttached {
			db = db.Omit("ProviderAccountID", "ProviderAccount")
		}
		db.Save(s)
	} else {
		o.DB.Model(s).Select(fields).Updates(s)
	}
	if r != nil {
		r.PublishServer(s)
	}
}

func (o *Orchestrator) setStatus(r *jobs.Run, s *models.Server, status string) {
	s.Status = status
	o.save(r, s, "status")
}

func (o *Orchestrator) fail(r *jobs.Run, s *models.Server, err error) error {
	s.Status = models.ServerError
	s.LastError = err.Error()
	o.save(r, s, "status", "last_error")
	return err
}

// recordCheck stores a check and updates the server's last-check fields.
func (o *Orchestrator) recordCheck(r *jobs.Run, s *models.Server, res *checker.Result) {
	o.storeCheck(r, s, res)
	if s != nil {
		now := time.Now()
		ok := res.OK
		s.LastCheckAt, s.LastCheckOK, s.LastCheckNote = &now, &ok, truncate(res.Summary, 255)
		o.save(r, s, "last_check_at", "last_check_ok", "last_check_note")
		o.DB.Model(&models.IPAddress{}).Where("address = ? AND server_id = ?", s.IPv4, s.ID).
			Updates(map[string]any{"last_check_at": now, "last_check_ok": ok})
	}
}

// storeCheck keeps a check in the history and the job log, nothing else.
func (o *Orchestrator) storeCheck(r *jobs.Run, s *models.Server, res *checker.Result) {
	run := models.CheckRun{Host: res.Host, Port: res.Port, Verdict: res.Verdict, OK: res.OK, Summary: truncate(res.Summary, 255)}
	if s != nil {
		run.ServerID = &s.ID
	}
	for _, p := range res.Probes {
		run.Probes = append(run.Probes, models.CheckProbe{
			Source: p.Source, Node: p.Node, Country: p.Country, City: p.City, ASN: p.ASN,
			Network: truncate(p.Network, 100), OK: p.OK, NoAnswer: p.NoAnswer, LatencyMs: p.LatencyMs, Error: truncate(p.Error, 255),
		})
	}
	o.DB.Create(&run)
	if r != nil {
		r.Info("check %s:%d → %s", res.Host, res.Port, res.Summary)
		for _, e := range res.Errors {
			r.Logf("warn", "check source error: %s", e)
		}
	}
}

// checkPort is where reachability is measured: the first enabled inbound once
// 3x-ui is configured, else sshd (the only thing listening on a fresh server).
// Iranian filtering is usually per IP, so either port answers the question.
func (o *Orchestrator) checkPort(s *models.Server) int {
	if ports := o.inboundPorts(s); len(ports) > 0 {
		return ports[0]
	}
	if p := o.Settings.Int(settings.CheckPreInstall); p > 0 {
		return p
	}
	return 22
}

// inboundPorts are the TCP ports of the inbounds a configured server
// listens on, the one reachability is measured on first.
func (o *Orchestrator) inboundPorts(s *models.Server) []int {
	if s.AppliedHash == "" {
		return nil
	}
	var ins []models.InboundTemplate
	// A CDN inbound may be missing on a server without SSL; prefer the
	// others. The check is TCP, so Hysteria2 (UDP only) never counts,
	// and only this server's add-on inbounds do.
	o.DB.Where("enabled = ? AND family IN ? AND protocol <> ? AND (addon_id = 0 OR addon_id = ?)", true, TemplateFamilies(s.Family()), "hysteria", s.CDNAddonID).
		Order("cdn, id").Find(&ins)
	certOK := s.SSL && s.Hostname != ""
	var ports []int
	for _, in := range ins {
		if (in.AddonID != 0 || inboundMatchesServer(in, s)) && forProfile(in, s.Profile) && (certOK || !NeedsCert(in)) {
			ports = append(ports, in.Port)
		}
	}
	return ports
}

// maxPortChecks bounds the extra checks of portBreakdown; every one spends
// probes of the check sources.
const maxPortChecks = 8

// portBreakdown checks the server's other inbound ports after its main one
// came back filtered, and says which answer from Iran: all closed means the
// IP is blocked, some open means one inbound was singled out. Each check is
// stored as a CheckRun; the server's last-check fields stay the main port's.
func (o *Orchestrator) portBreakdown(ctx context.Context, r *jobs.Run, s *models.Server, mainPort int) string {
	var open, closed, unknown []string
	closed = append(closed, strconv.Itoa(mainPort))
	n := 0
	for _, port := range o.inboundPorts(s) {
		if port == mainPort {
			continue
		}
		if n++; n > maxPortChecks {
			break
		}
		res := o.Check(ctx, s.PublicIP(), port)
		o.storeCheck(r, s, res)
		switch res.Verdict {
		case checker.Healthy:
			open = append(open, strconv.Itoa(port))
		case checker.Filtered:
			closed = append(closed, strconv.Itoa(port))
		default:
			unknown = append(unknown, strconv.Itoa(port))
		}
	}
	if n == 0 {
		return ""
	}
	out := "پورت‌های بسته: " + strings.Join(closed, "، ")
	if len(open) > 0 {
		out += " | باز: " + strings.Join(open, "، ")
	} else if len(unknown) == 0 {
		out += " (کل IP بسته است)"
	}
	if len(unknown) > 0 {
		out += " | نامشخص: " + strings.Join(unknown, "، ")
	}
	return out
}

func (o *Orchestrator) poolUse(s *models.Server) {
	if s.IPv4 == "" {
		return
	}
	var ip models.IPAddress
	err := o.DB.Where("address = ? AND provider_account_id = ?", s.IPv4, s.ProviderAccountID).First(&ip).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		ip = models.IPAddress{Address: s.IPv4, ProviderAccountID: s.ProviderAccountID}
	}
	ip.Ref = s.IPRef
	ip.Region = s.Region
	ip.Status = models.IPInUse
	ip.ServerID = &s.ID
	o.DB.Save(&ip)
}

// poolRetire records what happened to an IP the server just left.
func (o *Orchestrator) poolRetire(s *models.Server, addr, ref string, kept, filtered bool, reusable bool, note string) {
	if addr == "" {
		return
	}
	var ip models.IPAddress
	err := o.DB.Where("address = ? AND provider_account_id = ?", addr, s.ProviderAccountID).First(&ip).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		ip = models.IPAddress{Address: addr, ProviderAccountID: s.ProviderAccountID, Region: s.Region}
	}
	now := time.Now()
	ip.Ref = ref
	ip.ServerID = nil
	ip.Reusable = kept && reusable
	ip.Note = truncate(note, 255)
	switch {
	case kept && filtered:
		ip.Status = models.IPFiltered
		ip.FilteredAt = &now
	case kept:
		ip.Status = models.IPKept
	default:
		ip.Status = models.IPReleased
	}
	if filtered && ip.FilteredAt == nil {
		ip.FilteredAt = &now
	}
	o.DB.Save(&ip)
}

// pickReusable returns a kept IP in the region whose filtering is old enough to
// be worth another try.
func (o *Orchestrator) pickReusable(accountID uint, region string) *models.IPAddress {
	hours := o.Settings.Int(settings.RotateRetryHours)
	cutoff := time.Now().Add(-time.Duration(hours) * time.Hour)
	var ip models.IPAddress
	err := o.DB.Where("provider_account_id = ? AND region = ? AND reusable = ? AND status IN ? AND (filtered_at IS NULL OR filtered_at < ?) AND (banned_until IS NULL OR banned_until < ?)",
		accountID, region, true, []string{models.IPFiltered, models.IPKept}, cutoff, time.Now()).
		Order("filtered_at").First(&ip).Error
	if err != nil {
		return nil
	}
	return &ip
}

func randomSuffix(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// sanitizeName keeps names valid as hostnames at every provider.
func sanitizeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

// cloudInit installs our key for root (the default user differs per image) and
// leaves everything else to the SSH install step, where its output is visible.
func cloudInit(pubKey string) string {
	return fmt.Sprintf(`#cloud-config
disable_root: false
ssh_pwauth: false
runcmd:
  - mkdir -p /root/.ssh && chmod 700 /root/.ssh
  - grep -qF '%[1]s' /root/.ssh/authorized_keys 2>/dev/null || echo '%[1]s' >> /root/.ssh/authorized_keys
  - chmod 600 /root/.ssh/authorized_keys
  - sed -i 's/^#\?PermitRootLogin.*/PermitRootLogin prohibit-password/' /etc/ssh/sshd_config
  - systemctl reload ssh || systemctl reload sshd || true
`, strings.TrimSpace(pubKey))
}

func (o *Orchestrator) createRequest(s *models.Server) providers.CreateRequest {
	return providers.CreateRequest{
		Name: s.Name, Region: s.Region, Plan: s.Plan, Image: s.Image,
		SSHPublicKey: o.Key.PublicKey, UserData: cloudInit(o.Key.PublicKey),
	}
}

// ipLabel is the server's addresses for logs: "1.2.3.4", or "2a01::1 (v4 1.2.3.4)".
func ipLabel(s *models.Server) string {
	if s.Family() == models.FamilyV6 {
		return fmt.Sprintf("%s (v4 %s)", s.IPv6, s.IPv4)
	}
	return s.IPv4
}

func instanceOf(s *models.Server) *providers.Instance {
	return &providers.Instance{Ref: s.ProviderRef, Name: s.Name, IPv4: s.IPv4, IPRef: s.IPRef, IPv6: s.IPv6, Region: s.Region, Status: "running"}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
