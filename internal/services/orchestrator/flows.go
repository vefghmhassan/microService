package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/cleanip"
	"microserver/internal/services/destination"
	"microserver/internal/services/linkgen"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
	"microserver/internal/services/sshx"
)

// errStillFiltered means every IP tried in this location was filtered.
var errStillFiltered = errors.New("still filtered")

type ProvisionParams struct {
	AccountID uint   `json:"account_id"`
	Name      string `json:"name"`
	Region    string `json:"region"`
	Zone      string `json:"zone,omitempty"`
	Plan      string `json:"plan"`
	Image     string `json:"image"`
	Country   string `json:"country"`
	Upload    *bool  `json:"upload"`
	BaseName  string `json:"base_name"`
	// IPFamily is "v4" (default) or "v6": what the server's configs use.
	IPFamily string `json:"ip_family"`
	// Attempt counts the servers already built and deleted for this request
	// because none of their configs worked.
	Attempt int `json:"attempt,omitempty"`
	// Role "master" builds the server of the master 3x-ui panel: 3x-ui
	// only, no template, no Iran check and nothing in vpn-pannel.
	Role string `json:"role,omitempty"`
}

type RotateParams struct {
	KeepOld   *bool  `json:"keep_old"`
	ReuseIPID uint   `json:"reuse_ip_id"`
	Reason    string `json:"reason"`
}

type VersionParams struct {
	Version string `json:"version"`
}

// ---- provision ----

func (o *Orchestrator) provision(ctx context.Context, r *jobs.Run) error {
	var p ProvisionParams
	if err := r.Params(&p); err != nil {
		return err
	}
	var acc models.ProviderAccount
	if err := o.DB.First(&acc, p.AccountID).Error; err != nil {
		return fmt.Errorf("provider account %d: %w", p.AccountID, err)
	}
	if providers.IsAWS(acc.Type) {
		return providers.ErrAWSAttachOnly
	}
	prov, err := o.Provider(&acc)
	if err != nil {
		return err
	}

	// The server row is created once; a resumed job finds it via its id.
	var s models.Server
	if r.Job.ServerID != nil {
		if err := o.DB.Preload("ProviderAccount").First(&s, *r.Job.ServerID).Error; err != nil {
			return err
		}
	} else {
		region := firstNonEmpty(p.Region, acc.DefaultRegion)
		name := sanitizeName(p.Name)
		if name == "" {
			name = sanitizeName(fmt.Sprintf("ms-%s-%s", region, randomSuffix(2)))
		}
		s = models.Server{
			Name: name, ProviderAccountID: acc.ID, Region: region,
			Plan:    firstNonEmpty(p.Plan, acc.DefaultPlan),
			Image:   firstNonEmpty(p.Image, acc.DefaultImage, prov.Capabilities().DefaultImage),
			Country: strings.ToUpper(firstNonEmpty(p.Country, acc.Country)),
			Status:  models.ServerCreating, SyncStatus: models.SyncPending, XUIScheme: "http",
			IPFamily: models.NormFamily(p.IPFamily),
		}
		newIdentity(&s, nil)
		if p.Role == models.RoleMaster {
			s.Role = models.RoleMaster
		}
		if s.Region == "" || s.Plan == "" {
			return errors.New("region and plan are required (set them on the request or as account defaults)")
		}
		var createErr error
		if _, ok := prov.(*providers.OVH); ok {
			s.OVHProvisionSlot = fmt.Sprintf("job:%d", r.Job.ID)
			createErr = o.DB.Where("ovh_provision_slot = ?", s.OVHProvisionSlot).FirstOrCreate(&s).Error
		} else {
			createErr = o.DB.Create(&s).Error
		}
		if createErr != nil {
			return createErr
		}
		r.SetServer(s.ID)
		s.ProviderAccount = &acc
	}
	r.Info("server %s (#%d) at %s %s/%s, IP%s", s.Name, s.ID, acc.Type, s.Region, s.Plan, s.Family())

	if !r.Done("create") {
		r.Step("create server")
		req := o.createRequest(&s)
		if ip := o.pickReusable(acc.ID, s.Region); ip != nil && prov.Capabilities().CanKeepOldIP && s.Family() == models.FamilyV4 {
			req.ReuseIPRef = ip.Ref
			r.Info("retrying kept IP %s (filtered since %v)", ip.Address, ip.FilteredAt)
		}
		if ovh, ok := prov.(*providers.OVH); ok {
			if s.ProviderRef == "" {
				inst, err := o.createOVHInstance(ctx, r, ovh, &s, req)
				if err != nil {
					if ctx.Err() != nil {
						return err
					}
					return o.fail(r, &s, fmt.Errorf("create: %w", err))
				}
				if err := o.saveOVHCreated(&s, inst); err != nil {
					if ctx.Err() != nil {
						return err
					}
					return o.fail(r, &s, err)
				}
				r.PublishServer(&s)
			}
		} else {
			inst, err := prov.Create(ctx, req)
			if err != nil {
				return o.fail(r, &s, fmt.Errorf("create: %w", err))
			}
			s.ProviderRef = inst.Ref
			o.save(r, &s, "provider_ref")
		}
		r.Mark("create")
	}

	if !r.Done("running") {
		r.Step("wait for boot")
		inst, err := providers.WaitRunning(ctx, prov, s.ProviderRef, 15*time.Minute)
		if err != nil {
			return o.fail(r, &s, fmt.Errorf("wait running: %w", err))
		}
		s.IPv4, s.IPRef, s.IPv6 = inst.IPv4, inst.IPRef, inst.IPv6
		s.IPSince = timeNow()
		if inst.Region != "" {
			s.Region = inst.Region
		}
		s.Status = models.ServerChecking
		o.save(r, &s, "ipv4", "ip_ref", "ipv6", "ip_since", "region", "status")
		o.poolUse(&s)
		if s.PublicIP() == "" {
			return o.fail(r, &s, fmt.Errorf("the provider gave the server no public IP%s", s.Family()))
		}
		r.Info("running at %s", ipLabel(&s))
		r.Mark("running")
	}

	if !r.Done("ssh") {
		r.Step("wait for SSH and cloud-init")
		if err := o.waitBooted(ctx, r, &s); err != nil {
			return o.fail(r, &s, err)
		}
		r.Mark("ssh")
	}

	if s.Role == models.RoleMaster {
		// The master is only reached from here (over SSH) and reaches the
		// nodes itself: it needs neither Iran nor a template.
		if !r.Done("install") {
			if err := o.installMaster(ctx, r, &s); err != nil {
				return o.fail(r, &s, err)
			}
			r.Mark("install")
		}
		s.Status = models.ServerActive
		s.LastError = ""
		o.save(r, &s, "status", "last_error")
		if err := o.setMaster(&s); err != nil {
			return err
		}
		o.notify("✅ پنل مادر %s آماده شد\nIP: %s", s.Name, s.PublicIP())
		return nil
	}

	if !r.Done("ip") {
		r.Step("check reachability from Iran")
		if err := o.ensureReachable(ctx, r, prov, &s); err != nil {
			return o.fail(r, &s, err)
		}
		r.Mark("ip")
	}

	if !r.Done("install") {
		if err := o.installAndApply(ctx, r, &s, ""); err != nil {
			return o.fail(r, &s, err)
		}
		r.Mark("install")
	}

	// Only configs that really work go to vpn-pannel; a server on which none
	// works is deleted and built again in the same place.
	g, err := o.gate(ctx, r, &s)
	if err != nil {
		return err
	}
	if g.none() && !r.Done("upload") {
		return o.rejectNewServer(r, &s, p.Attempt, 0, func(next int) error {
			np := p
			np.Attempt, np.Name = next, ""
			_, err := o.Engine.Enqueue(KindProvision, nil, np, r.Job.Source)
			return err
		})
	}

	upload := o.Settings.Bool(settings.VPNPanelAuto)
	if p.Upload != nil {
		upload = *p.Upload
	}
	if upload && !r.Done("upload") {
		if err := o.uploadLinks(ctx, r, &s, p.BaseName, g.only()); err != nil {
			// The server works; only the hand-off failed and can be retried.
			r.Logf("warn", "upload to vpn-pannel failed: %v", err)
		} else {
			r.Mark("upload")
		}
	}

	s.Status = models.ServerActive
	s.LastError = ""
	o.save(r, &s, "status", "last_error")
	o.startWatch(&s, 0)
	o.notify("✅ سرور %s آماده شد\nIP: %s\n%s", s.Name, s.PublicIP(), s.LastCheckNote)
	return nil
}

// waitBooted blocks until sshd accepts our key and cloud-init has finished.
// Nothing may check or power-cycle a server before this: a probe against a
// half-booted machine reads as "filtered", and a power-off during cloud-init
// can leave sshd without host keys.
func (o *Orchestrator) waitBooted(ctx context.Context, r *jobs.Run, s *models.Server) error {
	remote, hostKey, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("server never accepted SSH: %w", err)
	}
	defer remote.Close()
	if s.SSHHostKey == "" && hostKey != "" {
		s.SSHHostKey = hostKey
		o.save(r, s, "ssh_host_key")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if _, err := remote.Run(waitCtx, "cloud-init status --wait >/dev/null 2>&1 || true", nil); err != nil {
		return fmt.Errorf("cloud-init: %w", err)
	}
	r.Info("SSH is up and cloud-init has finished")
	return nil
}

// waitServing waits until the server is booted and, once 3x-ui is configured,
// until xray is listening on the port being checked. Checking a machine that
// is still coming back from a power cycle reads as "filtered" and wastes IPs.
func (o *Orchestrator) waitServing(ctx context.Context, r *jobs.Run, s *models.Server) error {
	if err := o.waitBooted(ctx, r, s); err != nil {
		return err
	}
	if s.AppliedHash == "" {
		return nil
	}
	port := o.checkPort(s)
	remote, _, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	defer remote.Close()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		conn, err := remote.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			conn.Close()
			r.Info("xray is listening on %d", port)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("nothing listens on port %d after boot: %w", port, err)
		}
		if err := sleep(ctx, 3*time.Second); err != nil {
			return err
		}
	}
}

// ensureReachable checks the server's IP from Iran and rotates until a healthy
// one is found or attempts run out.
func (o *Orchestrator) ensureReachable(ctx context.Context, r *jobs.Run, prov providers.Provider, s *models.Server) error {
	maxAttempts := o.Settings.Int(settings.RotateMaxAttempts)
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	// Filtered IPs are held for the rest of the loop: Hetzner, for one, hands a
	// just-released IP straight back, and the loop would bounce between the
	// same two blocked addresses. They are released (or kept, per settings)
	// once the loop ends either way.
	var held []heldIP
	defer func() { o.releaseHeld(r, prov, s, held) }()
	canHold := prov.Capabilities().CanKeepOldIP
	downRetries, unknownRetries := 0, 0
	for attempt := 1; ; {
		res := &checker.Result{}
		if until, banned := o.isBanned(s.PublicIP()); banned {
			// Filtered or swapped away recently: no check spent, rotate again.
			r.Info("%s is banned until %s; treating it as filtered", s.PublicIP(), until.Format("2006-01-02 15:04"))
			res.Verdict = checker.Filtered
		} else {
			res = o.Check(ctx, s.PublicIP(), o.checkPort(s))
			o.recordCheck(r, s, res)
		}
		switch res.Verdict {
		case checker.Healthy:
			return nil
		case checker.Down:
			// Usually sshd is still starting; nothing to do with filtering.
			if downRetries++; downRetries > 6 {
				return fmt.Errorf("%s does not answer from outside Iran either; giving up", s.PublicIP())
			}
			if err := sleep(ctx, o.RetryDelay); err != nil {
				return err
			}
			continue
		case checker.Unknown:
			if unknownRetries++; unknownRetries > 2 {
				r.Logf("warn", "not enough Iranian probes answered; continuing without a verdict")
				return nil
			}
			if err := sleep(ctx, o.RetryDelay); err != nil {
				return err
			}
			continue
		}
		// Filtered.
		if attempt >= maxAttempts {
			return fmt.Errorf("%w after %d IPs", errStillFiltered, attempt)
		}
		attempt++
		r.Info("%s is filtered; getting a new IP (attempt %d/%d)", s.PublicIP(), attempt, maxAttempts)
		keep := canHold
		rot, err := o.rotateOnce(ctx, r, prov, s, &keep, 0, true)
		if err != nil {
			return err
		}
		if rot.OldKept && rot.OldIPRef != "" {
			held = append(held, heldIP{addr: rot.OldIP, ref: rot.OldIPRef})
		}
		if err := o.waitServing(ctx, r, s); err != nil {
			return err
		}
	}
}

// rotateOnce gives the server one new IP and records both addresses.
type heldIP struct{ addr, ref string }

// releaseHeld lets go of IPs held during a reachability loop, unless the
// settings say filtered IPs are kept for a later retry.
func (o *Orchestrator) releaseHeld(r *jobs.Run, prov providers.Provider, s *models.Server, held []heldIP) {
	if len(held) == 0 || o.Settings.Bool(settings.RotateKeepOld) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, h := range held {
		if err := prov.ReleaseIP(ctx, h.ref); err != nil && !errors.Is(err, providers.ErrNotFound) {
			r.Logf("warn", "release filtered IP %s: %v", h.addr, err)
			continue
		}
		o.poolRetire(s, h.addr, h.ref, false, true, false, "filtered; released after the job")
		o.banIP(r, s.ProviderAccountID, s.Region, h.addr, "filtered")
		r.Info("released filtered IP %s", h.addr)
	}
}

// rotateOnce moves the server to a new IP. oldFiltered records whether the IP
// being left was filtered, as opposed to a manual or test rotation.
func (o *Orchestrator) rotateOnce(ctx context.Context, r *jobs.Run, prov providers.Provider, s *models.Server, keepOld *bool, reuseIPID uint, oldFiltered bool) (*providers.RotateResult, error) {
	keep := o.Settings.Bool(settings.RotateKeepOld)
	if keepOld != nil {
		keep = *keepOld
	}
	caps := prov.Capabilities()
	if o.prefixRotation(r, prov, s) {
		// Another address of the server's own /64: no rebuild, no new server.
		res, err := o.rotateInPrefix(ctx, r, s)
		if err == nil {
			o.banIP(r, s.ProviderAccountID, s.Region, res.OldIP, "rotated away in /64")
			return res, nil
		}
		r.Logf("warn", "rotating inside the /64 failed (%v); rotating through the provider", err)
	}
	opts := providers.RotateOptions{KeepOld: keep && caps.CanKeepOldIP, Create: o.createRequest(s), IPv6: s.Family() == models.FamilyV6}
	if opts.IPv6 {
		// A kept IPv4 would not change the address clients use.
		reuseIPID = 0
	}
	if reuseIPID != 0 {
		var ip models.IPAddress
		if err := o.DB.First(&ip, reuseIPID).Error; err != nil {
			return nil, fmt.Errorf("ip %d: %w", reuseIPID, err)
		}
		opts.ReuseIPRef = ip.Ref
	} else if caps.CanKeepOldIP && !opts.IPv6 {
		if ip := o.pickReusable(s.ProviderAccountID, s.Region); ip != nil {
			opts.ReuseIPRef = ip.Ref
			r.Info("retrying kept IP %s", ip.Address)
		}
	}

	prevStatus := s.Status
	o.setStatus(r, s, models.ServerRotating)
	r.Info("rotating via %s (keep old: %t)", caps.RotateMethod, opts.KeepOld)
	var res *providers.RotateResult
	var err error
	ovh, isOVH := prov.(*providers.OVH)
	if isOVH {
		res, err = o.rotateOVH(ctx, r, ovh, s, opts.Create)
	} else {
		res, err = prov.RotateIP(ctx, instanceOf(s), opts)
	}
	if err != nil {
		s.Status = prevStatus
		o.save(r, s, "status")
		return nil, fmt.Errorf("rotate: %w", err)
	}
	oldPublic := s.PublicIP()
	s.IPv4, s.IPRef, s.IPv6 = res.Instance.IPv4, res.Instance.IPRef, res.Instance.IPv6
	s.IPSince = timeNow()
	if res.Recreated {
		s.ProviderRef = res.Instance.Ref
		s.SSHHostKey = ""
		s.AppliedHash = ""
		s.SyncStatus = models.SyncPending
		s.XUIPort = 0
		s.XUIToken = ""
		// The fresh panel knows neither the master's token nor the old
		// IP certificate; a node join mints and issues them again.
		s.NodeToken = ""
		s.IPCert, s.CertIP, s.CertNotAfter = false, "", nil
		// A rebuilt machine is installed and applied from scratch, so it
		// can take a new identity; an IP swapped in place keeps its own.
		o.renewIdentity(s)
	}
	s.RotateCount++
	s.Status = prevStatus
	fields := []string{"ipv4", "ip_ref", "ipv6", "ip_since", "provider_ref", "ssh_host_key", "applied_hash",
		"sync_status", "xui_port", "xui_token", "node_token", "ip_cert", "cert_ip", "cert_not_after",
		"identity_seed", "identity_ver", "reality_sni", "reality_sni_auto", "profile", "role", "rotate_count", "status"}
	if isOVH {
		s.OVHCreateIntent = ""
		if r.Job.Kind == KindRotate && !r.Done("rotate") {
			s.OVHRotationJobID = r.Job.ID
		}
		if err := o.DB.Model(s).Select(append(fields, "ovh_create_intent", "ovh_rotation_job_id")).Updates(s).Error; err != nil {
			return nil, err
		}
		r.PublishServer(s)
	} else {
		o.save(r, s, fields...)
	}
	o.poolRetire(s, res.OldIP, res.OldIPRef, res.OldKept, oldFiltered, caps.CanKeepOldIP, "rotated away")
	banReason := "rotated away"
	if oldFiltered {
		banReason = "filtered; rotated away"
	}
	o.banIP(r, s.ProviderAccountID, s.Region, res.OldIP, banReason)
	if oldPublic != res.OldIP {
		o.banIP(r, s.ProviderAccountID, s.Region, oldPublic, banReason)
	}
	o.poolUse(s)
	if s.Family() == models.FamilyV6 {
		r.Info("new IPv6 %s (old %s)", s.IPv6, oldPublic)
	} else {
		r.Info("new IP %s (old %s %s)", s.IPv4, res.OldIP, map[bool]string{true: "kept", false: "released"}[res.OldKept])
	}
	return res, nil
}

// ---- rotate ----

func (o *Orchestrator) rotate(ctx context.Context, r *jobs.Run) error {
	var p RotateParams
	if err := r.Params(&p); err != nil {
		return err
	}
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if s.SSHAttached {
		return ErrSSHProviderOperation
	}
	if s.IsAWS() {
		return errors.New("use the AWS power workflow")
	}
	prov, err := o.Provider(s.ProviderAccount)
	if err != nil {
		return err
	}
	oldUploaded := firstNonEmpty(s.UploadedIP, s.PublicIP())
	if p.Reason != "" {
		r.Info("reason: %s", p.Reason)
	}

	if r.GetString("online_before") == "" {
		// Users on the old IP: the low-online watch compares against them.
		r.Set("online_before", strconv.Itoa(s.OnlineCount))
	}
	if !r.Done("rotate") {
		r.Step("rotate IP")
		recreated := s.OVHRotationJobID != 0 && s.OVHRotationJobID == r.Job.ID
		if !recreated {
			// The old IP counts as filtered only if the last check said so.
			oldFiltered := s.Status == models.ServerFiltered || (s.LastCheckOK != nil && !*s.LastCheckOK)
			res, err := o.rotateOnce(ctx, r, prov, s, p.KeepOld, p.ReuseIPID, oldFiltered)
			if err != nil {
				return o.fail(r, s, err)
			}
			recreated = res.Recreated
		}
		if recreated {
			r.Set("recreated", "true")
		}
		r.Mark("rotate")
	}

	if !r.Done("ssh") {
		r.Step("wait for the server to come back")
		// A recreated server has no 3x-ui yet, so only boot can be awaited.
		wait := o.waitServing
		if r.GetString("recreated") == "true" {
			wait = o.waitBooted
		}
		if err := wait(ctx, r, s); err != nil {
			return o.fail(r, s, err)
		}
		r.Mark("ssh")
	}

	if !r.Done("ip") {
		r.Step("check new IP from Iran")
		if r.GetString("recreated") == "true" {
			// Nothing but sshd listens yet; check there.
			s.AppliedHash = ""
		}
		if err := o.ensureReachable(ctx, r, prov, s); err != nil {
			if errors.Is(err, errStillFiltered) && o.fallbackToNextLocation(r, s) {
				return nil
			}
			return o.fail(r, s, err)
		}
		r.Mark("ip")
	}

	if r.GetString("recreated") == "true" && !r.Done("install") {
		if err := o.installAndApply(ctx, r, s, ""); err != nil {
			return o.fail(r, s, err)
		}
		r.Mark("install")
	}

	if !r.Done("dns") {
		_ = o.syncDNS(ctx, r, s)
		r.Mark("dns")
	}

	if !r.Done("dest") {
		r.Step("update vpn-pannel")
		if err := o.moveDestination(ctx, r, s, oldUploaded); err != nil {
			if s.AdsOnly {
				s.Status, s.AdsOnlyPending, s.AdsOnlyError = models.ServerActive, enableAdsOnly, truncate(err.Error(), 500)
				saveErr := o.DB.Model(s).Select("status", "ads_only_pending", "ads_only_error").Updates(s).Error
				r.PublishServer(s)
				return errors.Join(err, saveErr)
			}
			r.Logf("warn", "vpn-pannel: %v", err)
		}
		r.Mark("dest")
	}

	s.Status = models.ServerActive
	s.LastError = ""
	o.save(r, s, "status", "last_error")
	o.startWatch(s, onlineBefore(r))
	if s.Role == models.RoleNode {
		// The certificate and the master's registration are for the old IP.
		id := s.ID
		if _, err := o.Engine.Enqueue(KindNodeJoin, &id, struct{}{}, r.Job.Source); err != nil {
			r.Logf("warn", "node: %v", err)
		}
	}
	o.notify("🔄 IP سرور %s عوض شد\n%s → %s", s.Name, oldUploaded, s.PublicIP())
	return nil
}

// fallbackToNextLocation hands a server whose location ran out of clean IPs
// to automatic placement, which builds its replacement elsewhere and moves
// the configs over. It reports whether it took over.
func (o *Orchestrator) fallbackToNextLocation(r *jobs.Run, s *models.Server) bool {
	if !o.Settings.Bool(settings.RotateFallback) {
		return false
	}
	var n int64
	o.DB.Model(&models.Location{}).Where("enabled = ? AND NOT (provider_account_id = ? AND region = ?)", true, s.ProviderAccountID, s.Region).Count(&n)
	if n == 0 {
		r.Logf("warn", "no other location in the priority list to fall back to")
		return false
	}
	up := o.Settings.Bool(settings.VPNPanelAuto)
	j, err := o.Engine.Enqueue(KindProvisionAuto, nil, AutoParams{
		Count: 1, Upload: &up, ReplaceServerID: s.ID, IPFamily: s.Family(),
		ExcludeAccountID: s.ProviderAccountID, ExcludeRegion: s.Region,
	}, r.Job.Source)
	if err != nil {
		r.Logf("warn", "fallback: %v", err)
		return false
	}
	o.setStatus(r, s, models.ServerFiltered)
	r.Info("no clean IP in %s; replacement is being built in the next location (job #%d)", s.Region, j.ID)
	o.notify("🌍 همه IPهای %s برای سرور %s فیلتر بودند؛ ساخت جایگزین در لوکیشن بعدی شروع شد", s.Region, s.Name)
	return true
}

// moveDestination points every vpn-pannel's configs at the server's link
// host. A panel that had none on the old address (never uploaded, or removed
// by hand) gets the links uploaded fresh. It fails only when no panel could
// be updated. A hostname that stays the same needs no move: DNS did it.
func (o *Orchestrator) moveDestination(ctx context.Context, r *jobs.Run, s *models.Server, oldIP string) error {
	if err := o.publicationMu.LockContext(ctx); err != nil {
		return err
	}
	defer o.publicationMu.Unlock()
	if s.AdsOnly {
		return o.refreshAdsOnlyDirect(ctx, s, oldIP, true, nil)
	}
	host := LinkHost(s)
	if oldIP != "" && oldIP == host {
		if s.UploadedIP != host {
			now := time.Now()
			s.UploadedIP, s.UploadedAt = host, &now
			o.save(r, s, "uploaded_ip", "uploaded_at")
		}
		if s.Hostname != "" {
			r.Info("links point at %s; vpn-pannel needs no change", host)
		}
		return nil
	}
	dests := o.Dests()
	if len(dests) == 0 {
		r.Info("vpn-pannel is not configured; skipped")
		return nil
	}
	if oldIP == "" {
		return nil
	}
	var fresh []NamedDest
	var errs []error
	moved := 0
	leftovers := false // some configs may still sit on oldIP
	if o.NodeOnly() {
		// No configs to move; what is still on the old address goes, and
		// the upload below only records the server as published.
		fresh, dests, leftovers = dests, nil, true
	}
	for _, d := range dests {
		res, err := d.ReplaceAddress(ctx, oldIP, host, destinationMoveCountry(s))
		if errors.Is(err, destination.ErrNoNodes) {
			r.Info("%s: no configs on %s; uploading", d.Name, oldIP)
			fresh = append(fresh, d)
			continue
		}
		if err != nil {
			// The move is one transaction on the panel side, so nothing
			// moved: the new links go up fresh and the old configs are
			// deleted with the old server (or retried until they are).
			r.Logf("warn", "%s: move failed (%v); uploading fresh", d.Name, err)
			errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
			fresh = append(fresh, d)
			leftovers = true
			continue
		}
		moved++
		r.Info("%s: %d configs moved, %d skipped", d.Name, res.Updated, res.Skipped)
		for _, e := range res.Errors {
			r.Logf("warn", "%s: %s", d.Name, e)
		}
		if res.Skipped > 0 {
			// Skipped configs stay on the old address; they are deleted
			// with the old server.
			r.Logf("warn", "%s: %d config(s) could not be moved from %s", d.Name, res.Skipped, oldIP)
			leftovers = true
		}
	}
	if len(fresh) > 0 {
		if err := o.uploadToLocked(ctx, r, s, "", fresh, nil); err != nil {
			errs = append(errs, err)
		} else {
			moved += len(fresh)
		}
	}
	if leftovers {
		// What did not move points at an address this server left. It is
		// deleted now, unless another server (the one being replaced) still
		// has it; that one's deletion clears it.
		o.deleteOnPanels(ctx, r, s.ID, []string{oldIP})
	}
	if moved == 0 {
		return errors.Join(errs...)
	}
	now := time.Now()
	s.UploadedIP, s.UploadedAt = host, &now
	cols := []string{"uploaded_ip", "uploaded_at"}
	if s.UploadedInbounds == "" {
		// The configs came over from the replaced server's address; this
		// server never recorded which inbounds they are, and everything
		// that needs the set (smart and balancer configs, the reconcile
		// after a template change) skips a server without it.
		if snap, err := LoadSnapshot(o.DB); err == nil {
			s.UploadedInbounds = joinIDs(uploadIDs(o.forUpload(snap, s)))
			cols = append(cols, "uploaded_inbounds")
		}
	}
	o.save(r, s, cols...)
	return nil
}

// ---- install / sync ----

func (o *Orchestrator) install(ctx context.Context, r *jobs.Run) error {
	var p InstallParams
	_ = r.Params(&p)
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if s.IsAWS() {
		return providers.ErrAWSAttachOnly
	}
	if s.SSHAttached && (s.SSHSetup != "" || p.Fresh || p.ReplaceServerID != 0) {
		return ErrSSHSetupState
	}
	o.assignHostname(r, s, p.ReplaceServerID)
	if !r.Done("install") {
		if err := o.installAndApply(ctx, r, s, p.Version); err != nil {
			return o.fail(r, s, err)
		}
		r.Mark("install")
	}
	// Jobs started before the config test moved ahead of the upload have
	// already handed their configs over; they are only tested.
	handed := r.Done("finish")
	if !r.Done("dns") && !handed {
		if s.Hostname != "" {
			r.Step("DNS " + s.Hostname)
			_ = o.syncDNS(ctx, r, s)
		}
		r.Mark("dns")
	}
	// Only configs that really work go to vpn-pannel, and a new server on
	// which none works is not kept.
	g, err := o.gate(ctx, r, s)
	if err != nil {
		return err
	}
	if p.Fresh && g.none() && !handed {
		return o.rejectNewServer(r, s, p.Attempt, p.ReplaceServerID, func(next int) error {
			_, err := o.Engine.Enqueue(KindProvisionAuto, nil, AutoParams{
				Count: 1, Upload: p.Upload, BaseName: p.BaseName, ReplaceServerID: p.ReplaceServerID,
				IPFamily: s.Family(), Reason: "no config worked on " + s.Name, Attempt: next,
			}, r.Job.Source)
			return err
		})
	}
	if p.ReplaceServerID != 0 && r.GetString("online_before") == "" {
		// Users on the replaced server: the low-online watch compares against them.
		var old models.Server
		if o.DB.Select("online_count").First(&old, p.ReplaceServerID).Error == nil {
			r.Set("online_before", strconv.Itoa(old.OnlineCount))
		}
	}
	if !handed {
		if err := o.handOver(ctx, r, s, p, g); err != nil {
			return err
		}
		r.Mark("finish")
	}
	s.Status = models.ServerActive
	s.LastError = ""
	o.save(r, s, "status", "last_error")
	o.startWatch(s, onlineBefore(r))
	if p.ReplaceServerID == 0 && p.Upload != nil {
		o.notify("✅ سرور %s آماده شد\nIP: %s\n%s", s.Name, s.PublicIP(), s.LastCheckNote)
	}
	return nil
}

func (o *Orchestrator) installAndApply(ctx context.Context, r *jobs.Run, s *models.Server, version string) error {
	r.Step("install 3x-ui")
	o.setStatus(r, s, models.ServerInstalling)
	remote, hostKey, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	defer remote.Close()
	if s.SSHHostKey == "" && hostKey != "" {
		s.SSHHostKey = hostKey
		o.save(r, s, "ssh_host_key")
	}
	if s.CDNAddonID != 0 {
		// CDN add-on: both records and the certificate come first, so the
		// panel is served over SSL on its grey name from the moment it opens.
		if s.Hostname != "" {
			r.Step("DNS " + s.Hostname)
			_ = o.syncDNS(ctx, r, s)
		}
		if err := o.pushCert(ctx, r, s, remote); err != nil {
			r.Logf("warn", "SSL: %v", err)
		}
		fresh := s.XUIPort == 0
		if err := o.installPanelOpts(ctx, r, s, remote, version, fresh); err != nil {
			return err
		}
		if s.CertNotAfter != nil {
			if err := o.setPanelCert(ctx, r, s, remote); err != nil {
				r.Logf("warn", "SSL: %v", err)
			}
		}
		if fresh {
			if err := o.setPanelListen(ctx, r, s, remote, o.Settings.Bool(settings.XUIPublic)); err != nil {
				r.Logf("warn", "%v", err)
			}
		}
		if err := o.ensureAddonXray(ctx, r, s, remote); err != nil {
			r.Logf("warn", "%v", err)
		}
	} else {
		if err := o.installPanel(ctx, r, s, remote, version); err != nil {
			return err
		}
		// Before the template: TLS inbounds need the files when xray starts.
		if err := o.pushCert(ctx, r, s, remote); err != nil {
			r.Logf("warn", "SSL: %v", err)
		}
	}

	r.Step("apply template")
	o.setStatus(r, s, models.ServerConfiguring)
	if err := o.applyWith(ctx, r, s, remote); err != nil {
		return err
	}
	if s.Role == models.RoleNode {
		// The server works without the master; a failed join is shown on
		// it and can be run again.
		if err := o.nodeJoin(ctx, r, s, remote); err != nil {
			r.Logf("warn", "node: %v", err)
		}
	}
	return nil
}

// installMaster installs 3x-ui on the master panel's server. The panel
// stays on localhost: this app reaches it through SSH.
func (o *Orchestrator) installMaster(ctx context.Context, r *jobs.Run, s *models.Server) error {
	r.Step("install 3x-ui (master panel)")
	o.setStatus(r, s, models.ServerInstalling)
	remote, hostKey, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	defer remote.Close()
	if s.SSHHostKey == "" && hostKey != "" {
		s.SSHHostKey = hostKey
		o.save(r, s, "ssh_host_key")
	}
	return o.installPanelOpts(ctx, r, s, remote, "", true)
}

func (o *Orchestrator) applyWith(ctx context.Context, r *jobs.Run, s *models.Server, remote Remote) error {
	if s.Role == models.RoleMaster {
		r.Info("the master panel carries no template")
		return nil
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	panel := o.PanelFor(s, remote)
	// What goes on the server depends on its xray (Hysteria2 needs 26+):
	// learn the version first when none is known yet.
	if !knownXray(s.XrayVersion) {
		if st, err := panel.Status(ctx); err == nil && knownXray(st.Xray.Version) {
			s.XrayVersion = st.Xray.Version
		}
	}
	// A server whose location lists no Reality SNI picks one it can reach.
	o.autoSNI(ctx, r, s, panel, snap)
	scoped := snap.For(s)
	if s.IsAWS() {
		for _, candidate := range scoped.Inbounds {
			if candidate.Enabled && candidate.Port == s.XUIPort {
				s.SyncStatus = models.SyncFailed
				o.save(r, s, "sync_status")
				return fmt.Errorf("inbound %q shares port %d with the existing 3x-ui panel", candidate.Remark, s.XUIPort)
			}
		}
	}
	if err := Apply(ctx, panel, scoped, r.Info); err != nil {
		s.SyncStatus = models.SyncFailed
		o.save(r, s, "sync_status")
		return err
	}
	if lightsailNetworkEnabled(s) {
		if err := o.reconcileLightsailNetwork(ctx, r, s, lightsailTemplatePorts(scoped), false, nil); err != nil {
			s.SyncStatus = models.SyncFailed
			o.save(r, s, "sync_status")
			return err
		}
	}
	if st, err := panel.Status(ctx); err == nil && knownXray(st.Xray.Version) {
		s.XrayVersion = st.Xray.Version
	}
	panelPort, subPort := ReservedPorts(o.Settings)
	if s.XUIPort > 0 {
		panelPort = s.XUIPort
	}
	if !s.IsAWS() {
		if _, err := remote.Run(ctx, "bash -c "+sshx.ShellQuote(hostTuningScript(scoped, panelPort, subPort)), nil); err != nil {
			r.Logf("warn", "firewall/BBR: %v", err)
		}
	}
	ns := o.forUpload(snap, s)
	if len(ns.Clean) == 0 && s.DNSProxied && s.Hostname != "" {
		ns.Clean, _ = cleanip.Pick(o.DB, o.Settings.Int(settings.CleanIPPerLink))
	}
	o.syncPanelPro(ctx, r, s, panel, ns)
	s.AppliedHash = snap.HashForServer(s)
	s.AddonHash = scoped.AddonHash
	s.SyncStatus = models.SyncSynced
	o.save(r, s, "applied_hash", "addon_hash", "sync_status", "xray_version")
	return nil
}

func (o *Orchestrator) sync(ctx context.Context, r *jobs.Run) error {
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if s.IsLightsail() {
		defer o.awsLock(s.ID)()
		s, err = o.loadServer(r)
		if err != nil {
			return err
		}
	}
	if s.IsAWS() && !awsCanUsePanel(s) {
		return errors.New("AWS panel is suspended")
	}
	if s.XUIPort == 0 {
		return errors.New("3x-ui is not installed on this server")
	}
	r.Step("sync template")
	if s.IsLightsail() {
		life, err := o.awsClient(s.ProviderAccount)
		if err != nil {
			return err
		}
		inst, err := inspectRunningAWS(ctx, life, s)
		if err != nil {
			return err
		}
		if inst.IPv4 != s.IPv4 {
			r.Info("Lightsail public IPv4 changed from %s to %s", s.IPv4, inst.IPv4)
			if err := o.saveLightsailIPv4(r, s, inst.IPv4); err != nil {
				return err
			}
		}
	}
	remote, _, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	defer remote.Close()
	if s.IsAWS() {
		o.assignHostname(r, s, 0)
		if err := o.syncDNS(ctx, r, s); err != nil {
			return err
		}
		if s.SSL {
			if err := o.pushCert(ctx, r, s, remote); err != nil {
				return err
			}
		}
	} else if err := o.ensureAddonXray(ctx, r, s, remote); err != nil {
		r.Logf("warn", "%v", err)
	}
	if err := o.applyWith(ctx, r, s, remote); err != nil {
		return err
	}
	// Configs uploaded while links still pointed at the hostname move to
	// the IP the links use now.
	if s.UploadedIP != "" && s.UploadedIP != LinkHost(s) {
		r.Step("move vpn-pannel configs")
		if err := o.moveDestination(ctx, r, s, s.UploadedIP); err != nil {
			r.Logf("warn", "vpn-pannel: %v", err)
		}
	}
	if err := o.reconcileUploads(ctx, r, s); err != nil {
		s.SyncStatus = models.SyncFailed
		o.save(r, s, "sync_status")
		return fmt.Errorf("vpn-pannel: %w", err)
	}
	o.queueAWSFirstUpload(r, s)
	if s.IsAWS() && s.Role == models.RoleNode && s.NodeID == 0 {
		return o.nodeJoin(ctx, r, s, remote)
	}
	return nil
}

func (o *Orchestrator) syncAll(ctx context.Context, r *jobs.Run) error {
	var p struct {
		Scope string `json:"scope"`
	}
	if err := r.Params(&p); err != nil {
		return err
	}
	var servers []models.Server
	q := o.DB.Where("status IN ? AND xui_port > 0 AND role <> ?", []string{models.ServerActive, models.ServerFiltered}, models.RoleMaster)
	switch p.Scope {
	case InboundAWS:
		q = q.Where("aws_identity <> ''")
	case InboundDefault:
		q = q.Where("aws_identity = ''")
	}
	if err := q.Find(&servers).Error; err != nil {
		return err
	}
	for i := range servers {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := servers[i].ID
		if _, err := o.Engine.Enqueue(KindSync, &id, struct{}{}, r.Job.Source); err != nil {
			return err
		}
	}
	r.Info("queued sync for %d servers", len(servers))
	return nil
}

// ---- upload ----

func (o *Orchestrator) upload(ctx context.Context, r *jobs.Run) error {
	var p uploadParams
	_ = r.Params(&p)
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if p.AWSPolicy {
		pending, err := o.awsFirstUploadPending(s)
		if err != nil || !pending {
			return err
		}
	} else if s.IsAWS() && !awsCanUsePanel(s) {
		return errors.New("AWS panel is suspended")
	}
	return o.uploadLinks(ctx, r, s, p.BaseName, nil)
}

// uploadLinks sends the server's links to every vpn-pannel. only narrows
// them to the given inbounds (those a config test passed); nil sends all.
func (o *Orchestrator) uploadLinks(ctx context.Context, r *jobs.Run, s *models.Server, baseName string, only map[uint]bool) error {
	r.Step("upload links to vpn-pannel")
	dests := o.Dests()
	if len(dests) == 0 {
		r.Info("vpn-pannel is not configured; skipped")
		return nil
	}
	return o.uploadTo(ctx, r, s, baseName, dests, only)
}

// AdsBaseName tells the two sets of a "both" panel apart: the ads set gets
// an "-ads" suffix so its names never collide with the normal set.
func AdsBaseName(base string, ads, both bool) string {
	if both && ads {
		return base + "-ads"
	}
	return base
}

// uploadTo sends the server's links to each of dests. It fails only when
// none of them took the upload.
func (o *Orchestrator) uploadTo(ctx context.Context, r *jobs.Run, s *models.Server, baseName string, dests []NamedDest, only map[uint]bool) error {
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	return o.uploadToLocked(ctx, r, s, baseName, dests, only)
}

func (o *Orchestrator) uploadToLocked(ctx context.Context, r *jobs.Run, s *models.Server, baseName string, dests []NamedDest, only map[uint]bool) error {
	if s.AdsOnly {
		removed := s.PanelRemovedAt
		s.PanelRemovedAt = nil
		if err := o.refreshAdsOnlyDirect(ctx, s, s.UploadedIP, true, only); err != nil {
			s.PanelRemovedAt = removed
			return err
		}
		return o.DB.Model(s).Update("panel_removed_at", nil).Error
	}

	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	us := o.forUpload(snap, s)
	if only != nil {
		var keep []models.InboundTemplate
		for _, t := range us.Inbounds {
			if only[t.ID] {
				keep = append(keep, t)
			} else if t.Enabled && t.Upload {
				r.Logf("warn", "%s did not pass the config test; left out of vpn-pannel", t.Remark)
			}
		}
		us.Inbounds = keep
	}
	urls, us, err := o.buildUploadEntries(ctx, us, s)
	if err != nil {
		if len(urls) == 0 {
			if only != nil && !s.IsAWS() && errors.Is(err, errNoUploadInbound) {
				return errors.New("no inbound marked for upload passed the config test")
			}
			return err
		}
		r.Logf("warn", "some links could not be built: %v", err)
	}
	var ordinals []int
	namedAWS := s.IsAWS() && s.AWSConfigNumbers != ""
	if namedAWS {
		baseName, ordinals, err = o.numberAWSUploads(ctx, s, urls)
		if err != nil {
			return err
		}
	} else if baseName == "" {
		baseName = firstNonEmpty(o.panelBaseName(s), strings.ToLower(firstNonEmpty(s.Country, "xx"))+"-"+s.Name)
	}
	var errs []error
	ok := 0
	managed, err := o.managedAdsDestinations()
	if err != nil {
		return err
	}
	if o.NodeOnly() {
		// Nothing goes up; the server still counts as published, which is
		// what puts its links in the balancer and smart configs.
		r.Info("node-only mode: %d links kept out of vpn-pannel", len(urls))
		ok, dests = 1, nil
	}
	var publications map[uint][]bool
	if s.IsAWS() {
		publications, err = awsPublished(s)
		if err != nil {
			return err
		}
	}
	for _, d := range dests {
		ads := d.Ads
		if len(ads) == 0 {
			ads = []bool{false}
		}
		for _, a := range ads {
			name := AdsBaseName(baseName, a, len(ads) > 1)
			if a && managed[d.ID] {
				if publications != nil && !slices.Contains(publications[d.ID], a) {
					publications[d.ID] = append(publications[d.ID], a)
				}
				ok++
				continue
			}
			var err error
			if namedAWS {
				err = o.uploadAWSConfigs(ctx, s, d, urls, ordinals, baseName, a)
			} else {
				err = d.Upload(ctx, destination.UploadRequest{Links: urls, BaseName: name, Country: s.Country, Ads: a})
			}
			if err != nil {
				r.Logf("warn", "%s: %v", d.Name, err)
				errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
				continue
			}
			if publications != nil && !slices.Contains(publications[d.ID], a) {
				publications[d.ID] = append(publications[d.ID], a)
			}
			ok++
			r.Info("%s: uploaded %d links as %s", d.Name, len(urls), name)
		}
	}
	if ok == 0 {
		return errors.Join(errs...)
	}
	now := time.Now()
	s.UploadedIP, s.UploadedAt = LinkHost(s), &now
	s.UploadedInbounds = joinIDs(uploadIDs(us))
	s.PanelRemovedAt = nil
	columns := []string{"uploaded_ip", "uploaded_at", "uploaded_inbounds", "panel_removed_at"}
	if publications != nil {
		encoded, err := json.Marshal(publications)
		if err != nil {
			return err
		}
		s.AWSPublications = string(encoded)
		columns = append(columns, "aws_publications")
	}
	if err := o.DB.Model(s).Select(columns).Updates(s).Error; err != nil {
		return err
	}
	r.PublishServer(s)
	if namedAWS {
		return errors.Join(errs...)
	}
	return nil
}

var errNoUploadInbound = errors.New("no inbound is marked for upload")

// buildUploadEntries shares link and JSON generation with the ads catalog.
func (o *Orchestrator) buildUploadEntries(ctx context.Context, us *Snapshot, s *models.Server) ([]string, *Snapshot, error) {
	if s.IsAWS() && len(uploadIDs(us)) == 0 {
		return nil, us, errors.New("در تمپلیت مشترک AWS، «بارگذاری» را برای اینباند فعال این سرور روشن کنید")
	}
	var urls []string
	var err error
	switch {
	case o.locationPanelJSON(s):
		urls, err = o.panelJSONEntries(ctx, us, s)
		if err != nil {
			return nil, us, fmt.Errorf("panel JSON configs: %w", err)
		}
	case s.IsAWS():
		us, err = o.awsLiveUploadSnapshot(ctx, us, s)
		if err != nil {
			return nil, us, err
		}
		urls, err = uploadEntries(us, LinkHost(s), linkgen.PanelLinksVia)
	default:
		urls, err = UploadEntries(us, LinkHost(s))
	}
	if len(urls) == 0 && err == nil {
		if s.IsAWS() {
			err = errors.New("در 3x-ui کانفیگ فعالی برای اینباندهای انتخاب‌شدهٔ AWS پیدا نشد")
		} else {
			err = errNoUploadInbound
		}
	}
	return urls, us, err
}

// uploadIDs are the IDs of the inbounds whose links go to vpn-pannel.
func uploadIDs(snap *Snapshot) map[uint]bool {
	ids := map[uint]bool{}
	for _, t := range snap.Inbounds {
		if t.Enabled && t.Upload {
			ids[t.ID] = true
		}
	}
	return ids
}

func joinIDs(ids map[uint]bool) string {
	list := make([]int, 0, len(ids))
	for id := range ids {
		list = append(list, int(id))
	}
	sort.Ints(list)
	parts := make([]string, len(list))
	for i, id := range list {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ",")
}

func splitIDs(v string) map[uint]bool {
	ids := map[uint]bool{}
	for _, p := range strings.Split(v, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
			ids[uint(n)] = true
		}
	}
	return ids
}

// reconcileUploads takes inbounds that were removed from the template (or
// disabled, or unmarked for upload) out of vpn-pannel. vpn-pannel cannot
// delete one config, so the server's address is cleared and what is still
// wanted goes up again. A server whose uploaded set is unknown (uploaded
// before this was tracked) is left alone.
func (o *Orchestrator) reconcileUploads(ctx context.Context, r *jobs.Run, s *models.Server) error {
	if err := o.publicationMu.LockContext(ctx); err != nil {
		return err
	}
	defer o.publicationMu.Unlock()
	if s.AdsOnly {
		return o.refreshAdsOnlyDirect(ctx, s, s.UploadedIP, true, nil)
	}
	if s.UploadedAt == nil || s.UploadedIP == "" || s.UploadedInbounds == "" {
		return nil
	}
	dests := o.Dests()
	if len(dests) == 0 {
		return nil
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	wanted := uploadIDs(o.forUpload(snap, s))
	keep := map[uint]bool{}
	removed := 0
	for id := range splitIDs(s.UploadedInbounds) {
		if wanted[id] {
			keep[id] = true
		} else {
			removed++
		}
	}
	if removed == 0 {
		return nil
	}
	r.Step("remove dropped inbounds from vpn-pannel")
	r.Info("%d inbound(s) left the template; clearing %s in vpn-pannel", removed, s.UploadedIP)
	var errs []error
	for _, d := range dests {
		if err := d.DeleteAddress(ctx, s.UploadedIP); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
			continue
		}
		if hd, ok := d.Destination.(HostDestination); ok && s.CDNHostname != "" {
			if err := hd.DeleteHost(ctx, s.CDNHostname); err != nil && !errors.Is(err, destination.ErrNoHostRoute) {
				r.Logf("warn", "%s: clean-IP configs: %v", d.Name, err)
			}
		}
	}
	if len(errs) > 0 {
		// The old set may still be there; the stored list stays, so the
		// next sync tries again.
		return errors.Join(errs...)
	}
	if len(keep) == 0 {
		s.UploadedInbounds = ""
		o.save(r, s, "uploaded_inbounds")
		r.Info("no inbound is marked for upload any more; vpn-pannel cleared")
		return nil
	}
	if err := o.uploadToLocked(ctx, r, s, "", dests, keep); err != nil {
		// Cleared but not re-sent: keep the old list so the next sync
		// uploads again instead of thinking nothing changed.
		return fmt.Errorf("re-upload after removal: %w", err)
	}
	return nil
}

// ---- unpublish ----

// unpublish deletes the server's configs from every vpn-pannel (links on its
// address and its CDN name, clean-IP configs matched by the CDN name) and
// forgets the upload; the server itself stays. The smart sync that follows
// the job drops its smart configs.
func (o *Orchestrator) unpublish(ctx context.Context, r *jobs.Run) error {
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if s.IsAWS() && !awsCanUsePanel(s) {
		return errors.New("AWS panel is suspended")
	}
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	if s.AdsOnly || s.AdsOnlyPublishing {
		return o.unpublishAdsOnly(ctx, r, s)
	}
	r.Step("remove configs from vpn-pannel")
	addrs := []string{}
	seen := map[string]bool{}
	for _, a := range []string{s.UploadedIP, LinkHost(s), s.PublicIP(), s.CDNHostname} {
		if a != "" && !seen[a] {
			seen[a] = true
			addrs = append(addrs, a)
		}
	}
	dests := o.Dests()
	var errs []error
	ok := 0
	for _, d := range dests {
		var derrs []error
		for _, addr := range addrs {
			if err := d.DeleteAddress(ctx, addr); err != nil {
				derrs = append(derrs, fmt.Errorf("%s: %s: %w", d.Name, addr, err))
				r.Logf("warn", "%s: could not delete configs on %s: %v (retried later)", d.Name, addr, err)
				o.queuePanelCleanup(d.ID, addr, err)
				continue
			}
			r.Info("%s: configs on %s deleted", d.Name, addr)
		}
		if len(derrs) == len(addrs) && len(addrs) > 0 {
			errs = append(errs, derrs...)
			continue
		}
		ok++
	}
	if len(dests) > 0 && ok == 0 {
		return errors.Join(errs...)
	}
	if s.CDNHostname != "" {
		o.retireCleanConfigs(ctx, r, s.CDNHostname, true)
	}
	now := time.Now()
	s.UploadedIP, s.UploadedAt, s.UploadedInbounds, s.PanelRemovedAt = "", nil, "", &now
	s.AWSPublications = ""
	o.save(r, s, "uploaded_ip", "uploaded_at", "uploaded_inbounds", "panel_removed_at", "aws_publications")
	o.notify("🧹 کانفیگ‌های سرور %s از پنل‌های مقصد حذف شد", s.Name)
	return nil
}

// ---- check ----

func (o *Orchestrator) check(ctx context.Context, r *jobs.Run) error {
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if s.IsAWS() && !awsCanUsePanel(s) {
		return errors.New("AWS panel is suspended")
	}
	if s.PublicIP() == "" {
		return fmt.Errorf("server has no IP%s", s.Family())
	}
	r.Step("check reachability from Iran")
	port := o.checkPort(s)
	res := o.Check(ctx, s.PublicIP(), port)
	o.recordCheck(r, s, res)
	switch res.Verdict {
	case checker.Filtered:
		if !s.SSHAttached {
			o.banServerIPs(r, s, "filtered (periodic check)")
		}
		if s.Status != models.ServerFiltered {
			o.setStatus(r, s, models.ServerFiltered)
			// Once per block: which of the other inbound ports still answer.
			ports := o.portBreakdown(ctx, r, s, port)
			if ports != "" {
				r.Info("%s", ports)
				ports = "\n" + ports
			}
			o.notify("⛔️ سرور %s (%s) فیلتر شده است\n%s%s", s.Name, s.PublicIP(), res.Summary, ports)
		}
		if !s.SSHAttached && o.Settings.Bool(settings.AutoRotate) && s.DeleteAt == nil {
			id := s.ID
			var err error
			if s.IsAWS() {
				_, err = o.QueueAWSPower(s, "rotate", "auto")
			} else {
				_, err = o.Engine.Enqueue(KindRotate, &id, RotateParams{Reason: "auto: filtered"}, "auto")
			}
			if err != nil {
				return err
			}
			r.Info("auto-rotate queued")
		}
	case checker.Healthy:
		if s.Status == models.ServerFiltered {
			o.setStatus(r, s, models.ServerActive)
			o.queueAWSFirstUpload(r, s)
			o.notify("✅ سرور %s (%s) دوباره در دسترس است", s.Name, s.PublicIP())
		}
	}
	return nil
}

// checkAll queues a check for every live server.
func (o *Orchestrator) checkAll(ctx context.Context, r *jobs.Run) error {
	var servers []models.Server
	o.DB.Where("status IN ? AND role <> ?", []string{models.ServerActive, models.ServerFiltered}, models.RoleMaster).Find(&servers)
	for i := range servers {
		id := servers[i].ID
		if _, err := o.Engine.Enqueue(KindCheck, &id, struct{}{}, r.Job.Source); err != nil {
			return err
		}
	}
	r.Info("queued checks for %d servers", len(servers))
	return nil
}

// ---- delete ----

func (o *Orchestrator) delete(ctx context.Context, r *jobs.Run) error {
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if s.SSHAttached {
		return o.detachSSH(ctx, r, s)
	}
	if s.IsAWS() || providers.IsAWS(s.ProviderAccount.Type) {
		return ErrAWSDeleteProtected
	}
	if s.Status == models.ServerDeleted {
		r.Info("server is already deleted")
		return nil
	}
	r.Step("delete server")
	o.setStatus(r, s, models.ServerDeleting)
	if s.ProviderAccount.Type == "ovh" {
		// Provision jobs can start before they have a server lock. Re-read
		// the create record after claiming deletion so it cannot be missed.
		if err := o.DB.Select("provider_ref", "ovh_create_intent").First(s, s.ID).Error; err != nil {
			return err
		}
	}
	if s.ProviderRef != "" || s.OVHCreateIntent != "" {
		prov, err := o.Provider(s.ProviderAccount)
		if err != nil {
			return err
		}
		if ovh, ok := prov.(*providers.OVH); ok && s.OVHCreateIntent != "" {
			pending, err := o.findOVHCreated(ctx, r, ovh, s)
			if err != nil {
				return o.fail(r, s, err)
			}
			if err := ovh.Delete(ctx, pending.Ref); err != nil && !errors.Is(err, providers.ErrNotFound) {
				return o.fail(r, s, err)
			}
			if err := o.clearOVHCreateIntent(s); err != nil {
				return o.fail(r, s, err)
			}
		}
		if s.ProviderRef != "" {
			err = prov.Delete(ctx, s.ProviderRef)
		}
		switch {
		case errors.Is(err, providers.ErrNotFound):
			// Deleted in the provider's console: only the panel's side is left.
			r.Logf("warn", "%s no longer exists at %s; removing it from the panel only", s.ProviderRef, s.ProviderAccount.Name)
		case err != nil:
			return o.fail(r, s, fmt.Errorf("delete: %w", err))
		}
		// IPs that belonged to the account separately (DigitalOcean reserved
		// IPs) are released too; Hetzner primary IPs go with the server.
		if s.ProviderAccount.Type == "digitalocean" && s.IPRef != "" {
			if err := prov.ReleaseIP(ctx, s.IPRef); err != nil && !errors.Is(err, providers.ErrNotFound) {
				r.Logf("warn", "release %s: %v", s.IPRef, err)
			}
		}
	}
	o.retire(ctx, r, s, false)
	o.notify("🗑 سرور %s حذف شد", s.Name)
	return nil
}

// retire does everything after the provider let go of a server: its IP rows
// are released, its DNS record removed, its configs deleted from every
// destination panel and the row marked deleted.
//
// The configs are deleted, not deactivated: a deleted server's configs only
// cluttered the panel. Every address they may sit on is cleared (the recorded
// upload address alone missed configs left behind by a hand-over that failed
// or skipped some, and those uploaded before it was recorded), except one a
// live server still uses, such as a name a replacement took over. A server
// that never uploaded and never had configs handed to it is left alone.
func (o *Orchestrator) retire(ctx context.Context, r *jobs.Run, s *models.Server, _ bool) {
	o.retireResources(ctx, r, s)
	s.Status = models.ServerDeleted
	o.save(r, s, "status")
}

func (o *Orchestrator) retireResources(ctx context.Context, r *jobs.Run, s *models.Server) {
	o.DB.Model(&models.IPAddress{}).Where("server_id = ? AND status = ?", s.ID, models.IPInUse).
		Updates(map[string]any{"status": models.IPReleased, "server_id": nil})
	o.removeDNS(ctx, r, s)
	o.nodeLeave(ctx, r, s)
	if s.Role == models.RoleMaster && o.Settings.Int(settings.NodeMasterID) == int(s.ID) {
		_ = o.Settings.Set(map[string]string{settings.NodeMasterID: "0"})
	}
	if s.AdsOnly || s.AdsOnlyPublishing {
		o.publicationMu.Lock()
		err := o.removeKnownPublications(ctx, s)
		o.publicationMu.Unlock()
		if err != nil {
			r.Logf("warn", "ads-only cleanup: %v", err)
		}
		return
	}
	if s.UploadedAt != nil || s.UploadedIP != "" {
		o.deleteOnPanels(ctx, r, s.ID, panelAddrs(s))
		// Clean-IP configs are matched by the orange name in SNI/Host.
		if s.CDNHostname != "" && !o.addressInUse(s.CDNHostname, s.ID) {
			o.retireCleanConfigs(ctx, r, s.CDNHostname, true)
		}
	}
}

// ---- versions ----

func (o *Orchestrator) xrayVersion(ctx context.Context, r *jobs.Run) error {
	var p VersionParams
	_ = r.Params(&p)
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	version := firstNonEmpty(p.Version, s.WantXrayVer, o.Settings.Get(settings.XrayVersion))
	if version == "" {
		return errors.New("no xray version given")
	}
	r.Step("install xray " + version)
	remote, _, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	defer remote.Close()
	panel := o.PanelFor(s, remote)
	if err := panel.InstallXray(ctx, version); err != nil {
		return err
	}
	if st, err := panel.Status(ctx); err == nil && knownXray(st.Xray.Version) {
		s.XrayVersion = st.Xray.Version
	} else {
		s.XrayVersion = strings.TrimPrefix(version, "v")
	}
	o.save(r, s, "xray_version")
	r.Info("xray is now %s", s.XrayVersion)
	return nil
}

func (o *Orchestrator) panelVersion(ctx context.Context, r *jobs.Run) error {
	var p VersionParams
	_ = r.Params(&p)
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	remote, _, err := o.Connect(ctx, s)
	if err != nil {
		return fmt.Errorf("ssh: %w", err)
	}
	defer remote.Close()
	if err := o.installPanel(ctx, r, s, remote, p.Version); err != nil {
		return err
	}
	return nil
}

// RemoteFor exposes an SSH session for callers outside jobs (e.g. reading
// live xray versions for the UI).
func (o *Orchestrator) RemoteFor(ctx context.Context, s *models.Server) (Remote, Panel, error) {
	remote, _, err := o.Connect(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	return remote, o.PanelFor(s, remote), nil
}

var _ Remote = (*sshx.Client)(nil)

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
