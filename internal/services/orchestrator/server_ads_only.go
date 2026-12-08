package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/linkgen"
)

const KindServerAdsOnly = "server_ads_only"

const (
	enableAdsOnly  = "enable"
	disableAdsOnly = "disable"
)

var ErrServerAdsOnlyConflict = errors.New("در وضعیت فعلی نمی‌توان حالت فقط ادز این سرور را تغییر داد")

func (o *Orchestrator) QueueServerAdsOnly(id uint, enabled bool, source string) (*models.Job, error) {
	direction := disableAdsOnly
	if enabled {
		direction = enableAdsOnly
	}
	var job *models.Job
	var dispatch bool
	err := o.DB.Transaction(func(tx *gorm.DB) error {
		var s models.Server
		if err := tx.First(&s, id).Error; err != nil {
			return err
		}
		if s.Status == models.ServerDeleted || s.Status == models.ServerDeleting || s.DeleteAt != nil || s.Role == models.RoleMaster {
			return ErrServerAdsOnlyConflict
		}
		var queued models.Job
		err := tx.Where("server_id = ? AND kind = ? AND status IN ?", id, KindServerAdsOnly,
			[]string{models.JobQueued, models.JobRunning}).First(&queued).Error
		if err == nil {
			if s.AdsOnlyPending != direction {
				return ErrServerAdsOnlyConflict
			}
			job = &queued
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if s.AdsOnlyPending == "" && s.AdsOnly == enabled {
			return nil
		}
		if err := tx.Model(&s).Updates(map[string]any{"ads_only_pending": direction, "ads_only_error": "", "ads_only_attempt_at": time.Now()}).Error; err != nil {
			return err
		}
		job, err = o.Engine.CreateQueued(tx, KindServerAdsOnly, &id, nil, source)
		dispatch = err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	if dispatch {
		o.publishServer(id)
		o.Engine.Dispatch(job)
	}
	return job, nil
}

func (o *Orchestrator) syncServerAdsOnly(ctx context.Context, r *jobs.Run) error {
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	s, err := o.loadServer(r)
	if err != nil || s.AdsOnlyPending == "" {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	r.Step("synchronise server publication mode")
	err = o.applyServerAdsOnly(ctx, r, s)
	if err != nil {
		s.AdsOnlyError = truncate(err.Error(), 500)
	} else {
		s.AdsOnlyError, s.AdsOnlyPending, s.AdsOnlyPublishing = "", "", false
	}
	s.AdsOnlyAttemptAt = timeNow()
	saveErr := o.DB.Model(s).Select("ads_only_pending", "ads_only_error", "ads_only_publishing", "ads_only_attempt_at").Updates(s).Error
	r.PublishServer(s)
	return errors.Join(err, saveErr)
}

func (o *Orchestrator) applyServerAdsOnly(ctx context.Context, r *jobs.Run, s *models.Server) error {
	if s.DeleteAt != nil || s.Status != models.ServerActive ||
		s.PanelRemovedAt != nil || (s.IsAWS() && !awsCanUsePanel(s)) {
		return errors.New("اعمال حالت انتشار در انتظار آماده شدن سرور و پایان توقف نمایش است")
	}
	if s.AdsOnlyPending == enableAdsOnly && s.LastCheckOK != nil && !*s.LastCheckOK {
		return errors.New("اعمال فقط ادز در انتظار تأیید سلامت سرور است")
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	links, used, err := o.serverPublicationLinks(ctx, snap, s)
	if err != nil {
		return err
	}
	addresses := panelAddrs(s)
	targets, err := o.planServerPublication(ctx, s, links, addresses)
	if err != nil {
		return err
	}
	managed, err := o.managedAdsDestinations()
	if err != nil {
		return err
	}
	if s.AdsOnlyPending == enableAdsOnly {
		return o.enableServerAdsOnly(ctx, r, s, used, links, addresses, targets, managed)
	}
	return o.disableServerAdsOnly(ctx, r, s, used, links, addresses, targets, managed)
}

func (o *Orchestrator) serverPublicationLinks(ctx context.Context, snap *Snapshot, s *models.Server) ([]string, *Snapshot, error) {
	us := o.forUpload(snap, s)
	if tested := splitIDs(s.UploadedInbounds); len(tested) != 0 {
		us.Inbounds = slices.DeleteFunc(slices.Clone(us.Inbounds), func(in models.InboundTemplate) bool { return !tested[in.ID] })
	}
	return o.buildUploadEntries(ctx, us, s)
}

func (o *Orchestrator) enableServerAdsOnly(ctx context.Context, r *jobs.Run, s *models.Server, used *Snapshot, links, addresses []string, targets []publicationTarget, managed map[uint]bool) error {
	adsCount := 0
	for _, t := range targets {
		if t.affectedNormal && !t.otherNormal {
			return fmt.Errorf("%s: این تغییر آخرین کانفیگ عادی فعال پنل را حذف می‌کند", t.Name)
		}
		if t.supportsAds {
			adsCount++
		}
	}
	if adsCount == 0 {
		return errors.New("هیچ پنل مقصد فعالی در حالت ادز یا هر دو تنظیم نشده است")
	}
	if err := o.DB.Model(s).Update("ads_only_publishing", true).Error; err != nil {
		return err
	}
	s.AdsOnlyPublishing = true
	// The catalog must see the server even when this is its first publication.
	if err := o.rememberAdsOnlyPublication(s, used); err != nil {
		return err
	}
	for _, t := range targets {
		if t.supportsAds && !managed[t.ID] && !o.NodeOnly() {
			if err := o.publishDirectRecords(ctx, t, s, links, addresses, true, true); err != nil {
				return fmt.Errorf("%s: %w", t.Name, err)
			}
		}
	}
	if len(managed) != 0 {
		if err := o.syncAdsLocked(ctx, r); err != nil {
			return err
		}
	}
	if err := o.syncPublicationDerived(ctx, r, true); err != nil {
		return err
	}
	for _, t := range targets {
		if !t.supportsAds {
			continue
		}
		if err := o.verifyServerAds(ctx, t, newPublicationConnections(links, addresses, s.CDNHostname)); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	if err := o.setAdsOnlyEffective(s, true); err != nil {
		return err
	}
	if err := o.syncPublicationDerived(ctx, r, false); err != nil {
		return err
	}
	for _, t := range targets {
		fresh, err := o.scanPublicationTarget(ctx, t.NamedDest, s, newPublicationConnections(links, addresses, s.CDNHostname))
		if err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		if fresh.affectedDerived {
			return fmt.Errorf("%s: یک کانفیگ عادی تجمیعی هنوز به سرور اشاره دارد", t.Name)
		}
		for _, row := range fresh.normal {
			if row.Active && !fresh.otherNormal {
				return fmt.Errorf("%s: کانفیگ عادی دیگری برای حفظ دسترسی اپ پیدا نشد", t.Name)
			}
			if err := t.panel.DeleteConfigRecord(ctx, row); err != nil {
				return fmt.Errorf("%s: %w", t.Name, err)
			}
		}
	}
	return nil
}

func (o *Orchestrator) verifyServerAds(ctx context.Context, t publicationTarget, c publicationConnections) error {
	rows, err := t.panel.ListPanelConfigs(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !row.Ads || !row.Active {
			continue
		}
		record, err := t.panel.ReadConfigRecord(ctx, row)
		if err != nil {
			return err
		}
		if own, _ := c.derivedMembers(record.Link); own {
			return nil
		}
	}
	return errors.New("پنل مقصد انتشار کانفیگ ادز این سرور را تأیید نکرد")
}

func (o *Orchestrator) disableServerAdsOnly(ctx context.Context, r *jobs.Run, s *models.Server, used *Snapshot, links, addresses []string, targets []publicationTarget, managed map[uint]bool) error {
	for _, t := range targets {
		if t.supportsNormal && !o.NodeOnly() {
			if err := o.publishDirectRecords(ctx, t, s, links, addresses, false, true); err != nil {
				return fmt.Errorf("%s: %w", t.Name, err)
			}
		}
	}
	if err := o.DB.Model(s).Update("ads_only_publishing", true).Error; err != nil {
		return err
	}
	s.AdsOnlyPublishing = true
	if err := o.setAdsOnlyEffective(s, false); err != nil {
		return err
	}
	if err := o.syncPublicationDerived(ctx, r, false); err != nil {
		return err
	}
	if err := o.rememberAdsOnlyPublication(s, used); err != nil {
		return err
	}
	policy, err := LoadAdsPolicy(o.DB)
	if err != nil {
		return err
	}
	for _, t := range targets {
		keepsAds := t.supportsAds && (!policy.Enabled || splitIDs(policy.ServerIDs)[s.ID])
		if keepsAds {
			continue
		}
		if t.affectedAds && !t.otherAds {
			return fmt.Errorf("%s: حذف آخرین کانفیگ ادز تا آماده شدن جایگزین معلق است", t.Name)
		}
		for _, row := range t.ads {
			if !managed[t.ID] {
				if err := t.panel.DeleteConfigRecord(ctx, row); err != nil {
					return fmt.Errorf("%s: %w", t.Name, err)
				}
			}
		}
	}
	return o.syncAdsExcluding(ctx, r, s.ID)
}

func (o *Orchestrator) setAdsOnlyEffective(s *models.Server, enabled bool) error {
	if err := o.DB.Model(s).Update("ads_only", enabled).Error; err != nil {
		return err
	}
	s.AdsOnly = enabled
	return nil
}

func (o *Orchestrator) rememberAdsOnlyPublication(s *models.Server, used *Snapshot) error {
	if s.UploadedAt == nil {
		now := time.Now()
		s.UploadedAt = &now
	}
	s.UploadedIP = LinkHost(s)
	s.UploadedInbounds = joinIDs(uploadIDs(used))
	return o.DB.Model(s).Select("uploaded_at", "uploaded_ip", "uploaded_inbounds").Updates(s).Error
}

func (o *Orchestrator) normalPublicationSelection() (map[uint]bool, error) {
	var ids []uint
	if err := o.DB.Model(&models.Server{}).Where("ads_only = ?", false).Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	selected := make(map[uint]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	return selected, nil
}

func (o *Orchestrator) syncPublicationDerived(ctx context.Context, r *jobs.Run, ads bool) error {
	return errors.Join(
		o.syncSmartPublication(ctx, r, SmartSyncParams{Verify: true}, &ads),
		o.syncNodePublication(ctx, r, &ads),
	)
}

// refreshAdsOnlyDirect is for already converted servers. Callers hold the
// publication lock and pass any earlier address still present on the panel.
func (o *Orchestrator) refreshAdsOnlyDirect(ctx context.Context, s *models.Server, earlier string, active bool, only map[uint]bool) error {
	if s.PanelRemovedAt != nil || s.DeleteAt != nil {
		return nil
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	us := o.forUpload(snap, s)
	if only != nil {
		us.Inbounds = slices.DeleteFunc(slices.Clone(us.Inbounds), func(in models.InboundTemplate) bool { return !only[in.ID] })
	}
	if len(uploadIDs(us)) == 0 {
		if err := o.removeKnownPublications(ctx, s); err != nil {
			return err
		}
		return o.rememberAdsOnlyPublication(s, us)
	}
	links, used, err := o.buildUploadEntries(ctx, us, s)
	if err != nil {
		return err
	}
	managed, err := o.managedAdsDestinations()
	if err != nil {
		return err
	}
	addresses := append(panelAddrs(s), earlier)
	c := newPublicationConnections(links, addresses, s.CDNHostname)
	for _, d := range o.Dests() {
		if !slices.Contains(d.Ads, true) || managed[d.ID] {
			continue
		}
		t, err := o.scanPublicationTarget(ctx, d, s, c)
		if err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
		if !o.NodeOnly() {
			if err := o.publishDirectRecords(ctx, t, s, links, addresses, true, active); err != nil {
				return fmt.Errorf("%s: %w", d.Name, err)
			}
		}
		if active || o.NodeOnly() {
			for _, row := range t.ads {
				slot, _, err := linkgen.ConfigSlot(row.Link, addresses...)
				if !o.NodeOnly() && err == nil && c.slots[slot] {
					continue
				}
				if err := t.panel.DeleteConfigRecord(ctx, row); err != nil {
					return fmt.Errorf("%s: %w", d.Name, err)
				}
			}
		}
	}
	return o.rememberAdsOnlyPublication(s, used)
}

func (o *Orchestrator) adsOnlyRenameTargets(s *models.Server) ([]NamedDest, error) {
	managed, err := o.managedAdsDestinations()
	if err != nil {
		return nil, err
	}
	var targets []NamedDest
	for _, d := range o.Dests() {
		if slices.Contains(d.Ads, true) && !managed[d.ID] {
			targets = append(targets, d)
		}
	}
	return targets, nil
}

func (o *Orchestrator) suspendAdsOnlyDirect(ctx context.Context, s *models.Server) error {
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	links, _, err := o.serverPublicationLinks(ctx, snap, s)
	if err != nil {
		return err
	}
	dests, err := o.adsOnlyRenameTargets(s)
	if err != nil {
		return err
	}
	c := newPublicationConnections(links, panelAddrs(s), s.CDNHostname)
	for _, d := range dests {
		t, err := o.scanPublicationTarget(ctx, d, s, c)
		if err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
		for _, row := range t.ads {
			if row.Active {
				if err := t.panel.SetNodeActive(ctx, row.ID, false); err != nil {
					return fmt.Errorf("%s: %w", d.Name, err)
				}
			}
		}
	}
	return nil
}

// RetryServerAdsOnly resumes partial transitions after the destination or
// server recovers. QueueServerAdsOnly deduplicates this with operator retries.
func (o *Orchestrator) RetryServerAdsOnly() {
	var servers []models.Server
	err := o.DB.Select("id", "ads_only_pending").Where(
		"ads_only_pending <> '' AND status = ? AND panel_removed_at IS NULL AND delete_at IS NULL AND (ads_only_attempt_at IS NULL OR ads_only_attempt_at <= ?)",
		models.ServerActive, time.Now().Add(-time.Minute)).
		Order("ads_only_attempt_at, id").Limit(50).Find(&servers).Error
	if err != nil {
		return
	}
	for _, s := range servers {
		if _, err := o.QueueServerAdsOnly(s.ID, s.AdsOnlyPending == enableAdsOnly, "schedule"); err != nil && !errors.Is(err, ErrServerAdsOnlyConflict) {
			o.notify("ads-only server %d: %v", s.ID, err)
		}
	}
}

// LockPublication also serializes config imports made from the dashboard.
func (o *Orchestrator) LockPublication() func() {
	o.publicationMu.Lock()
	return o.publicationMu.Unlock
}

func (o *Orchestrator) CheckOrdinaryImport(links []string) error {
	var servers []models.Server
	if err := o.DB.Where("ads_only = ? AND status NOT IN ?", true,
		[]string{models.ServerDeleting, models.ServerDeleted}).Find(&servers).Error; err != nil {
		return err
	}
	for _, s := range servers {
		hosts := panelAddrs(&s)
		for _, link := range links {
			addr, _ := linkgen.ConfigAddress(link)
			if slices.ContainsFunc(hosts, func(a string) bool { return normalizedAppHost(a) == normalizedAppHost(addr) }) ||
				(s.CDNHostname != "" && destination.ConfigUsesRouteHost(link, s.CDNHostname)) {
				return fmt.Errorf("سرور %s برای انتشار فقط ادز تنظیم شده است", s.Name)
			}
		}
	}
	return nil
}

func (o *Orchestrator) unpublishAdsOnly(ctx context.Context, r *jobs.Run, s *models.Server) error {
	if s.PanelRemovedAt == nil {
		s.PanelRemovedAt = timeNow()
		if err := o.DB.Model(s).Update("panel_removed_at", s.PanelRemovedAt).Error; err != nil {
			return err
		}
		r.PublishServer(s)
	}
	err := errors.Join(o.removeKnownPublications(ctx, s), o.syncAdsLocked(ctx, r),
		o.syncPublicationDerived(ctx, r, true), o.syncPublicationDerived(ctx, r, false))
	if err != nil {
		return err
	}
	s.UploadedIP, s.UploadedInbounds, s.AWSPublications, s.AdsOnlyRecords = "", "", "", ""
	s.UploadedAt = nil
	return o.DB.Model(s).Select("uploaded_ip", "uploaded_inbounds", "uploaded_at", "aws_publications", "ads_only_records").Updates(s).Error
}

func (o *Orchestrator) removeKnownPublications(ctx context.Context, s *models.Server) error {
	known, err := adsOnlyRecords(s)
	if err != nil || len(known) == 0 {
		return err
	}
	managed, err := o.managedAdsDestinations()
	if err != nil {
		return err
	}
	for _, d := range o.Dests() {
		if len(known[d.ID]) == 0 {
			continue
		}
		panel, ok := d.Destination.(publicationPanel)
		if !ok {
			return fmt.Errorf("%s: پنل مقصد بررسی بر اساس شناسه را پشتیبانی نمی‌کند", d.Name)
		}
		rows, err := panel.ListPanelConfigs(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
		for _, row := range rows {
			if known[d.ID][row.ID] == "" || (row.Ads && managed[d.ID]) {
				continue
			}
			record, err := panel.ReadConfigRecord(ctx, row)
			if err != nil {
				return fmt.Errorf("%s: %w", d.Name, err)
			}
			if known[d.ID][row.ID] != publicationRecordHash(record) {
				return fmt.Errorf("%s: کانفیگ #%d پس از انتشار تغییر کرده است", d.Name, row.ID)
			}
			if err := panel.DeleteConfigRecord(ctx, record); err != nil {
				return fmt.Errorf("%s: %w", d.Name, err)
			}
		}
	}
	return nil
}

func (o *Orchestrator) handOverAdsOnly(ctx context.Context, r *jobs.Run, s, old *models.Server, only map[uint]bool) error {
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	s.AdsOnly, s.AdsOnlyRecords = true, old.AdsOnlyRecords
	s.UploadedIP = firstNonEmpty(old.UploadedIP, old.PublicIP())
	if err := o.DB.Model(s).Select("ads_only", "ads_only_records", "uploaded_ip").Updates(s).Error; err != nil {
		return err
	}
	if err := o.refreshAdsOnlyDirect(ctx, s, s.UploadedIP, true, only); err != nil {
		return err
	}
	// Include the replacement in the catalog before relinquishing the old
	// server. If publishing fails, keep both machines available for retry.
	s.Status = models.ServerActive
	if err := o.DB.Model(s).Update("status", s.Status).Error; err != nil {
		return err
	}
	if err := o.syncAdsLocked(ctx, r); err != nil {
		return err
	}
	if err := o.syncPublicationDerived(ctx, r, true); err != nil {
		return err
	}
	r.PublishServer(s)
	if err := o.DB.Model(old).Updates(map[string]any{
		"uploaded_ip": "", "uploaded_at": nil, "ads_only_records": "", "panel_removed_at": time.Now(),
	}).Error; err != nil {
		return err
	}
	_, err := o.Engine.Enqueue(KindDelete, &old.ID, struct{}{}, r.Job.Source)
	return err
}
