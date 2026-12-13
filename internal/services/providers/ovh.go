package providers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ovh/go-ovh/ovh"
)

// OVHcloud Public Cloud: https://eu.api.ovh.com/console/
//
// Requests are signed with an application key/secret and a consumer key.
// Rotation recreates the instance (floating IPs need a private network and a
// gateway, which is more moving parts than a fresh hourly instance).
type OVH struct {
	c       *ovh.Client
	project string
}

const ovhDefaultImage = "Ubuntu 24.04"

type ovhCreds struct {
	Endpoint          string `json:"endpoint"`
	ApplicationKey    string `json:"application_key"`
	ApplicationSecret string `json:"application_secret"`
	ConsumerKey       string `json:"consumer_key"`
	ProjectID         string `json:"project_id"`
}

func init() {
	Register(Descriptor{
		Type: "ovh", Name: "OVHcloud Public Cloud",
		Fields: []Field{
			{Key: "endpoint", Label: "Endpoint", Optional: true, Hint: "ovh-eu, ovh-ca or ovh-us"},
			{Key: "application_key", Label: "Application key"},
			{Key: "application_secret", Label: "Application secret", Secret: true},
			{Key: "consumer_key", Label: "Consumer key", Secret: true},
			{Key: "project_id", Label: "Project ID (serviceName)"},
		},
		Capabilities: Capabilities{RotateMethod: RotateRecreate, DefaultImage: ovhDefaultImage},
		Docs:         "https://docs.ovhcloud.com/en/guides/manage-and-operate/api/first-steps",
	}, func(raw json.RawMessage) (Provider, error) {
		var c ovhCreds
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		if c.ApplicationKey == "" || c.ApplicationSecret == "" || c.ConsumerKey == "" || c.ProjectID == "" {
			return nil, errors.New("credentials: application_key, application_secret, consumer_key and project_id are required")
		}
		endpoint := firstNonEmpty(c.Endpoint, "ovh-eu")
		client, err := ovh.NewClient(endpoint, c.ApplicationKey, c.ApplicationSecret, c.ConsumerKey)
		if err != nil {
			return nil, err
		}
		client.Client.Timeout = 60 * time.Second
		return &OVH{c: client, project: c.ProjectID}, nil
	})
}

func (o *OVH) Type() string { return "ovh" }
func (o *OVH) Capabilities() Capabilities {
	return Capabilities{RotateMethod: RotateRecreate, DefaultImage: ovhDefaultImage}
}

func (o *OVH) path(p string) string { return "/cloud/project/" + url.PathEscape(o.project) + p }

// CreateScope identifies the project and API endpoint across credential renewals.
func (o *OVH) CreateScope() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(o.c.Endpoint()+"\n"+o.project)))
}

func ovhErr(err error) error {
	var apiErr *ovh.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %s", ErrNotFound, apiErr.Message)
		case http.StatusUnauthorized, http.StatusForbidden:
			if IsCapacityErr(apiErr) {
				return fmt.Errorf("OVHcloud instance quota or capacity: %w", err)
			}
			return fmt.Errorf("OVHcloud API access denied: %w", err)
		}
	}
	return err
}

type ovhInstance struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Region      string `json:"region"`
	IPAddresses []struct {
		IP      string `json:"ip"`
		Type    string `json:"type"`
		Version int    `json:"version"`
	} `json:"ipAddresses"`
}

func (s *ovhInstance) instance() *Instance {
	status := strings.ToLower(s.Status)
	if s.Status == "ACTIVE" {
		status = "running"
	}
	inst := &Instance{Ref: s.ID, Name: s.Name, Status: status, Region: s.Region}
	for _, a := range s.IPAddresses {
		switch {
		case a.Type != "public":
		case a.Version == 4 && inst.IPv4 == "":
			inst.IPv4 = a.IP
		case a.Version == 6 && inst.IPv6 == "":
			inst.IPv6 = hostIPv6(a.IP)
		}
	}
	return inst
}

func (o *OVH) Validate(ctx context.Context) error {
	return ovhErr(o.c.GetWithContext(ctx, o.path(""), nil))
}

func (o *OVH) Regions(ctx context.Context) ([]Option, error) {
	var names []string
	if err := o.c.GetWithContext(ctx, o.path("/region"), &names); err != nil {
		return nil, ovhErr(err)
	}
	opts := make([]Option, 0, len(names))
	for _, n := range names {
		opts = append(opts, Option{ID: n, Name: n})
	}
	return opts, nil
}

type ovhFlavor struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Region    string `json:"region"`
	VCPUs     int    `json:"vcpus"`
	RAM       int    `json:"ram"`
	Disk      int    `json:"disk"`
	Available bool   `json:"available"`
	OSType    string `json:"osType"`
	PlanCodes struct {
		Hourly string `json:"hourly"`
	} `json:"planCodes"`
}

func (f ovhFlavor) linux() bool { return !strings.EqualFold(f.OSType, "windows") }

func (o *OVH) flavors(ctx context.Context, region string) ([]ovhFlavor, error) {
	var flavors []ovhFlavor
	q := ""
	if region != "" {
		q = "?region=" + url.QueryEscape(region)
	}
	if err := o.c.GetWithContext(ctx, o.path("/flavor"+q), &flavors); err != nil {
		return nil, fmt.Errorf("OVHcloud plans for %s: %w", region, ovhErr(err))
	}
	return flavors, nil
}

func (o *OVH) Plans(ctx context.Context, region string) ([]Option, error) {
	flavors, err := o.flavors(ctx, region)
	if err != nil {
		return nil, err
	}
	opts := make([]Option, 0, len(flavors))
	var codes []string
	hourlyByID := make(map[string]string)
	for _, f := range flavors {
		if f.ID == "" || !f.Available || !f.linux() || (region != "" && f.Region != "" && f.Region != region) {
			continue
		}
		opts = append(opts, Option{
			ID: f.ID, Name: fmt.Sprintf("%s — %d vCPU / %dMB / %dGB", f.Name, f.VCPUs, f.RAM, f.Disk),
			Description: f.Name,
		})
		if f.PlanCodes.Hourly != "" {
			codes = append(codes, f.PlanCodes.Hourly)
			hourlyByID[f.ID] = f.PlanCodes.Hourly
		}
	}
	prices := o.hourlyPrices(ctx, codes)
	for i := range opts {
		opts[i].PriceHourlyDisplay = prices[hourlyByID[opts[i].ID]]
	}
	return opts, nil
}

func (o *OVH) hourlyPrices(ctx context.Context, codes []string) map[string]string {
	if len(codes) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var me struct {
		Subsidiary string `json:"ovhSubsidiary"`
		Currency   struct {
			Code string `json:"code"`
		} `json:"currency"`
	}
	if err := o.c.GetWithContext(ctx, "/me", &me); err != nil || me.Subsidiary == "" {
		return nil
	}
	slices.Sort(codes)
	prices := make(map[string]string)
	for batch := range slices.Chunk(slices.Compact(codes), 25) {
		q := url.Values{"ovhSubsidiary": {me.Subsidiary}, "planCodes": {strings.Join(batch, ",")}}
		var catalog struct {
			Plans []struct {
				Code   string `json:"planCode"`
				Prices []struct {
					Code      string `json:"planCode"`
					Period    string `json:"period"`
					Catalog   bool   `json:"catalog"`
					Formatted string `json:"formattedPrice"`
				} `json:"prices"`
			} `json:"plans"`
		}
		path := "/order/catalog/formatted/cloudPlans?" + q.Encode()
		if err := o.c.CallAPIWithContext(ctx, http.MethodGet, path, nil, &catalog, false); err != nil {
			break
		}
		for _, plan := range catalog.Plans {
			for _, price := range plan.Prices {
				if price.Code == plan.Code && price.Catalog && price.Period == "hour" && price.Formatted != "" {
					prices[plan.Code] = strings.TrimSpace(price.Formatted + " " + me.Currency.Code)
					break
				}
			}
		}
	}
	return prices
}

func (o *OVH) Images(ctx context.Context, region string) ([]Option, error) {
	if strings.TrimSpace(region) == "" {
		return nil, errors.New("OVHcloud region is required")
	}
	var images []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Region string `json:"region"`
		Status string `json:"status"`
	}
	if err := o.c.GetWithContext(ctx, o.path("/image?osType=linux&region="+url.QueryEscape(region)), &images); err != nil {
		return nil, fmt.Errorf("OVHcloud images for %s: %w", region, ovhErr(err))
	}
	opts := make([]Option, 0, len(images))
	for _, im := range images {
		if im.ID != "" && (im.Region == "" || im.Region == region) && (im.Status == "" || strings.EqualFold(im.Status, "active")) {
			opts = append(opts, Option{ID: im.ID, Name: im.Name})
		}
	}
	return opts, nil
}

func (o *OVH) createSelection(ctx context.Context, req CreateRequest) (string, string, error) {
	if req.Region == "" || req.Plan == "" {
		return "", "", errors.New("OVHcloud region and plan are required")
	}
	flavors, err := o.flavors(ctx, req.Region)
	if err != nil {
		return "", "", err
	}
	var plan string
	for _, f := range flavors {
		if !f.linux() || (f.Region != "" && f.Region != req.Region) || (f.ID != req.Plan && !strings.EqualFold(f.Name, req.Plan)) {
			continue
		}
		if !f.Available {
			return "", "", fmt.Errorf("OVHcloud plan %q has no capacity in %s", req.Plan, req.Region)
		}
		plan = f.ID
		break
	}
	if plan == "" {
		return "", "", fmt.Errorf("OVHcloud plan %q was not found in %s", req.Plan, req.Region)
	}
	images, err := o.Images(ctx, req.Region)
	if err != nil {
		return "", "", err
	}
	image := firstNonEmpty(req.Image, ovhDefaultImage)
	for _, im := range images {
		if im.ID == image || strings.EqualFold(im.Name, image) {
			return plan, im.ID, nil
		}
	}
	return "", "", fmt.Errorf("OVHcloud image %q was not found in %s", image, req.Region)
}

func (o *OVH) findSSHKey(ctx context.Context, pub string) (string, error) {
	var keys []struct {
		ID        string `json:"id"`
		PublicKey string `json:"publicKey"`
	}
	if err := o.c.GetWithContext(ctx, o.path("/sshkey"), &keys); err != nil {
		return "", ovhErr(err)
	}
	for _, k := range keys {
		if k.ID != "" && keyBody(k.PublicKey) == keyBody(pub) {
			return k.ID, nil
		}
	}
	return "", nil
}

func (o *OVH) sshKeyID(ctx context.Context, pub string) (string, error) {
	if id, err := o.findSSHKey(ctx, pub); id != "" || err != nil {
		return id, err
	}
	var created struct {
		ID string `json:"id"`
	}
	sum := sha256.Sum256([]byte(keyBody(pub)))
	body := map[string]string{"name": fmt.Sprintf("microserver-%x", sum[:8]), "publicKey": strings.TrimSpace(pub)}
	if err := o.c.PostWithContext(ctx, o.path("/sshkey"), body, &created); err != nil {
		// In a batch another job can import the same key between GET and POST.
		if id, _ := o.findSSHKey(ctx, pub); id != "" {
			return id, nil
		}
		return "", fmt.Errorf("OVHcloud SSH key: %w", ovhErr(err))
	}
	if created.ID == "" {
		return "", errors.New("OVHcloud SSH key response is missing its ID")
	}
	return created.ID, nil
}

func (o *OVH) Create(ctx context.Context, req CreateRequest) (*Instance, error) {
	return o.CreateTracked(ctx, req, nil)
}

// ErrOVHCreateUnknown means OVHcloud may have accepted a purchase.
var ErrOVHCreateUnknown = errors.New("OVHcloud create outcome is unknown")

// CreateTracked persists the request through beforeSubmit just before POST.
func (o *OVH) CreateTracked(ctx context.Context, req CreateRequest, beforeSubmit func() error) (*Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	plan, img, err := o.createSelection(ctx, req)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"name":           req.Name,
		"flavorId":       plan,
		"imageId":        img,
		"region":         req.Region,
		"monthlyBilling": false,
	}
	if req.UserData != "" {
		body["userData"] = req.UserData
	}
	if req.SSHPublicKey != "" {
		id, err := o.sshKeyID(ctx, req.SSHPublicKey)
		if err != nil {
			return nil, err
		}
		body["sshKeyId"] = id
	}
	request, err := o.c.NewRequest(http.MethodPost, o.path("/instance"), body, true)
	if err != nil {
		return nil, ovhErr(err)
	}
	// A redirect must not replay a paid create request.
	request.GetBody = nil
	if beforeSubmit != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := beforeSubmit(); err != nil {
			return nil, err
		}
	}
	var out ovhInstance
	response, err := o.c.Do(request.WithContext(ctx))
	if err == nil {
		err = o.c.UnmarshalResponse(response, &out)
	}
	if err != nil {
		var apiErr *ovh.APIError
		if errors.As(err, &apiErr) && apiErr.Code >= 400 && apiErr.Code < 500 && apiErr.Code != http.StatusRequestTimeout {
			return nil, ovhErr(err)
		}
		return nil, fmt.Errorf("%w for %s: %w", ErrOVHCreateUnknown, req.Name, ovhErr(err))
	}
	if out.ID == "" {
		return nil, fmt.Errorf("%w for %s: instance ID missing from response", ErrOVHCreateUnknown, req.Name)
	}
	return out.instance(), nil
}

// FindCreated searches only this project and region for the unique name sent at create.
func (o *OVH) FindCreated(ctx context.Context, region, name string) (*Instance, error) {
	var rows []ovhInstance
	if err := o.c.GetWithContext(ctx, o.path("/instance?region="+url.QueryEscape(region)), &rows); err != nil {
		return nil, ovhErr(err)
	}
	var match *Instance
	for _, row := range rows {
		if row.Name != name || row.ID == "" || (row.Region != "" && row.Region != region) || strings.EqualFold(row.Status, "DELETED") {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple OVHcloud instances match %s in %s", name, region)
		}
		match = row.instance()
	}
	return match, nil
}

func (o *OVH) Get(ctx context.Context, ref string) (*Instance, error) {
	var out ovhInstance
	if err := o.c.GetWithContext(ctx, o.path("/instance/"+url.PathEscape(ref)), &out); err != nil {
		return nil, ovhErr(err)
	}
	return out.instance(), nil
}

func (o *OVH) Delete(ctx context.Context, ref string) error {
	return ovhErr(o.c.DeleteWithContext(ctx, o.path("/instance/"+url.PathEscape(ref)), nil))
}

func (o *OVH) RotateIP(ctx context.Context, inst *Instance, opts RotateOptions) (*RotateResult, error) {
	opts.KeepOld = false
	opts.ReuseIPRef = ""
	return recreate(ctx, o, inst, opts, nil)
}

func (o *OVH) ReleaseIP(context.Context, string) error { return nil }
