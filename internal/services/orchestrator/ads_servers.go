package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/linkgen"
	"microserver/internal/services/smart"
)

const KindAdsSync = "ads_sync"

func duplicateAdsURLs(destinations []models.Destination) map[string]bool {
	seen, duplicate := map[string]bool{}, map[string]bool{}
	for _, d := range destinations {
		if d.Enabled && d.SupportsAds() {
			url := strings.TrimRight(d.URL, "/")
			duplicate[url] = seen[url]
			seen[url] = true
		}
	}
	return duplicate
}

type AdsPanelPreview struct {
	ID      uint   `json:"id"`
	Name    string `json:"name"`
	Configs int    `json:"configs"`
	Remove  int    `json:"remove"`
	Error   string `json:"error,omitempty"`
}

func LoadAdsPolicy(db *gorm.DB) (models.AdsServerPolicy, error) {
	policy := models.AdsServerPolicy{ID: 1}
	err := db.First(&policy, 1).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return policy, err
}

// ManagedAdsDestinations also blocks legacy writes while activation or release
// is pending, including a request whose HTTP response may have been lost.
func ManagedAdsDestinations(db *gorm.DB) (map[uint]bool, error) {
	policy, err := LoadAdsPolicy(db)
	if err != nil {
		return nil, err
	}
	return managedAdsDestinationsFor(db, policy)
}

func managedAdsDestinationsFor(db *gorm.DB, policy models.AdsServerPolicy) (map[uint]bool, error) {
	out := map[uint]bool{}
	var claimed []models.AdsDestinationSync
	if err := db.Where("claimed = ?", true).Find(&claimed).Error; err != nil {
		return nil, err
	}
	for _, row := range claimed {
		out[row.DestinationID] = true
	}
	if policy.Enabled {
		var rows []models.Destination
		if err := db.Where("enabled = ?", true).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.SupportsAds() {
				out[row.ID] = true
			}
		}
	}
	return out, nil
}

func (o *Orchestrator) managedAdsDestinations() (map[uint]bool, error) {
	return ManagedAdsDestinations(o.DB)
}

func (o *Orchestrator) QueueAdsSync() {
	if o == nil || o.Engine == nil || o.SyncJobsPaused() {
		return
	}
	o.adsQueue.Lock()
	defer o.adsQueue.Unlock()
	managed, err := o.managedAdsDestinations()
	if err != nil || len(managed) == 0 {
		return
	}
	var queued int64
	if err := o.DB.Model(&models.Job{}).Where("kind = ? AND status IN ?", KindAdsSync, []string{models.JobQueued, models.JobRunning}).Count(&queued).Error; err != nil || queued != 0 {
		return
	}
	if _, err := o.Engine.Enqueue(KindAdsSync, nil, nil, "auto"); err != nil && !errors.Is(err, jobs.ErrPaused) {
		o.notify("ads sync: %v", err)
	}
}

func (o *Orchestrator) PreviewAds(ctx context.Context, policy models.AdsServerPolicy) ([]AdsPanelPreview, error) {
	var rows []models.Destination
	if err := o.DB.Where("enabled = ?", true).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]AdsPanelPreview, 0)
	if !policy.Enabled {
		return out, nil
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return nil, err
	}
	duplicates := duplicateAdsURLs(rows)
	for _, d := range rows {
		if !d.SupportsAds() {
			continue
		}
		item := AdsPanelPreview{ID: d.ID, Name: d.Name}
		if duplicates[strings.TrimRight(d.URL, "/")] {
			item.Error = "این آدرس برای بیش از یک پنل ادز ثبت شده است"
			out = append(out, item)
			continue
		}
		result, err := o.publishAds(ctx, snap, d, policy, &models.AdsDestinationSync{}, true, 0)
		if err != nil {
			item.Error = err.Error()
		} else {
			item.Configs, item.Remove = result.Configs, result.Remove
		}
		out = append(out, item)
	}
	return out, nil
}

func (o *Orchestrator) syncAds(ctx context.Context, r *jobs.Run) error {
	if err := o.publicationMu.LockContext(ctx); err != nil {
		return err
	}
	defer o.publicationMu.Unlock()
	return o.syncAdsLocked(ctx, r)
}

func (o *Orchestrator) syncAdsLocked(ctx context.Context, r *jobs.Run) error {
	return o.syncAdsExcluding(ctx, r, 0)
}

func (o *Orchestrator) syncAdsExcluding(ctx context.Context, r *jobs.Run, excluded uint) error {
	o.adsRun.Lock()
	defer o.adsRun.Unlock()
	policy, err := LoadAdsPolicy(o.DB)
	if err != nil {
		return err
	}
	managed, err := managedAdsDestinationsFor(o.DB, policy)
	if err != nil || len(managed) == 0 {
		return err
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return err
	}
	var rows []models.Destination
	if err := o.DB.Order("id").Find(&rows).Error; err != nil {
		return err
	}

	r.Step("sync ads destinations")
	var failures []error
	duplicates := duplicateAdsURLs(rows)
	for _, d := range rows {
		if !managed[d.ID] {
			continue
		}
		state := models.AdsDestinationSync{DestinationID: d.ID}
		if err := o.DB.First(&state, d.ID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var result destination.ManagedAdsResult
		var err error
		if policy.Enabled && d.Enabled && d.SupportsAds() && duplicates[strings.TrimRight(d.URL, "/")] {
			err = errors.New("این آدرس برای بیش از یک پنل ادز ثبت شده است")
		} else {
			result, err = o.publishAds(ctx, snap, d, policy, &state, false, excluded)
		}
		if err != nil {
			state.Error = truncate(err.Error(), 500)
			failures = append(failures, fmt.Errorf("%s: %w", d.Name, err))
			r.Logf("warn", "%s: %v", d.Name, err)
			// publishAds records ownership before any write that might have
			// succeeded remotely, even when its response was lost.
			var latest models.AdsDestinationSync
			if e := o.DB.First(&latest, d.ID).Error; e == nil {
				state.Claimed = latest.Claimed
			} else if !errors.Is(e, gorm.ErrRecordNotFound) {
				return e
			}
		} else {
			state.Claimed, state.Error = result.Enabled, ""
			state.PolicyRevision, state.PanelRevision = policy.Revision, result.Revision
			state.Configs, state.Removed = result.Configs, result.Remove
			now := time.Now()
			state.AppliedAt = &now
			r.Info("%s: %d ads configs, %d removed", d.Name, result.Configs, result.Remove)
		}
		if err := o.DB.Save(&state).Error; err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

func (o *Orchestrator) publishAds(ctx context.Context, snap *Snapshot, d models.Destination, policy models.AdsServerPolicy, state *models.AdsDestinationSync, preview bool, excluded uint) (destination.ManagedAdsResult, error) {
	client := destination.NewVPNPanel(d.URL, d.Email, string(d.Password))
	remote, err := client.ManagedAdsStatus(ctx)
	legacy := errors.Is(err, destination.ErrManagedAdsUnavailable)
	if legacy {
		remote.Enabled = state.Claimed
	} else if err != nil {
		return destination.ManagedAdsResult{}, err
	}
	enabled := policy.Enabled && d.Enabled && d.SupportsAds()
	if !enabled && !remote.Enabled {
		return remote, nil
	}
	request := destination.ManagedAdsRequest{Enabled: enabled, Replace: enabled || d.Enabled, Revision: remote.Revision}
	if request.Replace {
		request.Configs = []destination.ManagedAdsConfig{}
		if d.SupportsAds() {
			var selected map[uint]bool
			if enabled {
				selected = splitIDs(policy.ServerIDs)
				var forced []uint
				if err := o.DB.Model(&models.Server{}).Where("ads_only = ? OR ads_only_publishing = ?", true, true).Pluck("id", &forced).Error; err != nil {
					return remote, err
				}
				for _, id := range forced {
					if id != excluded {
						selected[id] = true
					}
				}
			}
			request.Configs, err = o.adsConfigs(ctx, snap, d, selected)
			if err != nil {
				return remote, err
			}
		}
	}
	if preview {
		if legacy {
			return client.ReconcileLegacyAds(ctx, request, true)
		}
		return client.PreviewManagedAds(ctx, request)
	}
	current, err := LoadAdsPolicy(o.DB)
	if err != nil {
		return remote, err
	}
	if current.Revision != policy.Revision {
		return remote, errors.New("ads selection changed while building configs")
	}
	var stored models.Destination
	if err := o.DB.First(&stored, d.ID).Error; err != nil {
		return remote, err
	}
	if !stored.UpdatedAt.Equal(d.UpdatedAt) {
		return remote, errors.New("destination changed while building ads configs")
	}
	payload, err := json.Marshal(request.Configs)
	if err != nil {
		return remote, err
	}
	hash := hashOf(string(payload))
	if !legacy && enabled && remote.Enabled && state.PanelRevision == remote.Revision && state.PayloadHash == hash {
		remote.Configs = state.Configs
		return remote, nil
	}
	if enabled && !state.Claimed {
		// Persist ownership before any remote side effect, including when a
		// restart or network failure interrupts this call.
		state.Claimed = true
		if err := o.DB.Save(state).Error; err != nil {
			return remote, err
		}
	}
	var result destination.ManagedAdsResult
	if legacy {
		result, err = client.ReconcileLegacyAds(ctx, request, false)
	} else {
		result, err = client.ApplyManagedAds(ctx, request)
	}
	if err == nil {
		state.PayloadHash = hash
	}
	return result, err
}

func (o *Orchestrator) adsConfigs(ctx context.Context, snap *Snapshot, d models.Destination, selected map[uint]bool) ([]destination.ManagedAdsConfig, error) {
	configs := make([]destination.ManagedAdsConfig, 0)
	var servers []models.Server
	q := o.DB.Preload("ProviderAccount").
		Where("status = ? AND role <> ? AND uploaded_at IS NOT NULL AND panel_removed_at IS NULL", models.ServerActive, models.RoleMaster).
		Where("last_check_ok IS NULL OR last_check_ok = ?", true)
	if selected != nil {
		ids := make([]uint, 0, len(selected))
		for id := range selected {
			ids = append(ids, id)
		}
		q = q.Where("id IN ?", ids)
	}
	if err := q.Order("id").Find(&servers).Error; err != nil {
		return nil, err
	}
	healthy := make(map[uint]bool, len(servers))
	for i := range servers {
		s := &servers[i]
		if s.IsAWS() && !awsCanUsePanel(s) {
			continue
		}
		healthy[s.ID] = true
		if o.NodeOnly() {
			continue
		}
		us := o.forUpload(snap, s)
		working := splitIDs(s.UploadedInbounds)
		if len(working) != 0 {
			us.Inbounds = slices.DeleteFunc(slices.Clone(us.Inbounds), func(t models.InboundTemplate) bool { return !working[t.ID] })
		}
		if len(uploadIDs(us)) == 0 {
			continue
		}
		if s.IsLightsail() {
			life, err := o.awsClient(s.ProviderAccount)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Name, err)
			}
			inst, err := inspectRunningAWS(ctx, life, s)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Name, err)
			}
			if inst.IPv4 != s.IPv4 {
				return nil, fmt.Errorf("%s: Lightsail reports IPv4 %s instead of %s; sync this server before publishing ads", s.Name, inst.IPv4, s.IPv4)
			}
		}
		links, _, err := o.buildUploadEntries(ctx, us, s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		base := []rune(AdsBaseName(smartBase(s), true, d.Mode() == models.AdsBoth))
		if len(base) > 80 {
			base = base[:80]
		}
		var ordinals []int
		if s.IsAWS() && s.AWSConfigNumbers != "" {
			var namedBase string
			namedBase, ordinals, err = o.numberAWSUploads(ctx, s, links)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Name, err)
			}
			base = []rune(AdsBaseName(namedBase, true, d.Mode() == models.AdsBoth))
		}
		for i, link := range links {
			// vpn-pannel's legacy import accepts these protocols as JSON.
			// Keep their transport/auth settings through the existing builder.
			if strings.HasPrefix(link, "ss://") || strings.HasPrefix(link, "hysteria2://") || strings.HasPrefix(link, "hy2://") {
				link, err = linkgen.ClientJSON(link)
				if err != nil {
					return nil, fmt.Errorf("%s: build ads JSON: %w", s.Name, err)
				}
			}
			name := fmt.Sprintf("%s-%d", string(base), i+1)
			if ordinals != nil {
				name = fmt.Sprintf("%s-%d", string(base), ordinals[i])
				link, err = linkgen.WithDisplayName(link, name)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", s.Name, err)
				}
			}
			configs = append(configs, destination.ManagedAdsConfig{
				Key: fmt.Sprintf("server/%d/%d", s.ID, i+1), Name: name,
				Link: link, Country: s.Country,
			})
		}
	}
	var profiles []models.SmartProfile
	if err := o.DB.Where("enabled = ?", true).Order("id").Find(&profiles).Error; err != nil {
		return nil, err
	}
	for _, p := range profiles {
		destIDs := csvSet(p.DestinationIDs)
		if len(destIDs) > 0 && !destIDs[fmt.Sprint(d.ID)] {
			continue
		}
		smart.Normalize(&p)
		targets, err := o.smartTargetsFor(snap, &p, healthy)
		if err != nil {
			return nil, err
		}
		rules := o.SmartRulesFor(&p)
		for _, t := range targets {
			if t.Off != "" {
				continue
			}
			name := AdsBaseName(t.Name, true, d.Mode() == models.AdsBoth)
			res, err := smart.Build(p, rules, t.Items, name)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			configs = append(configs, destination.ManagedAdsConfig{
				Key: fmt.Sprintf("smart/%d/%d", p.ID, t.ServerID), Name: name,
				Link: res.JSON, Country: t.Country,
			})
		}
	}
	for _, g := range o.nodeGroups() {
		ads := g.Ads
		if len(ads) == 0 {
			ads = d.AdsValues()
		}
		if !slices.Contains(ads, true) {
			continue
		}
		items, off := o.nodeBalancerFor(snap, g, healthy)
		if off != "" {
			continue
		}
		p := nodeProfile(g)
		name := AdsBaseName(p.Name, true, len(ads) > 1)
		res, err := smart.Build(p, nil, items, name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		configs = append(configs, destination.ManagedAdsConfig{
			Key: fmt.Sprintf("balancer/%d", g.ModeID), Name: name,
			Link: res.JSON, Country: strings.ToUpper(g.Country),
		})
	}
	return configs, nil
}

func AdsServerIDs(policy models.AdsServerPolicy) []uint {
	ids := make([]uint, 0)
	for id := range splitIDs(policy.ServerIDs) {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func WithAdsServerIDs(policy models.AdsServerPolicy, ids []uint) models.AdsServerPolicy {
	selected := make(map[uint]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	policy.ServerIDs = joinIDs(selected)
	return policy
}
