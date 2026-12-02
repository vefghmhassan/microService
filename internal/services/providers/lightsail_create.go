package providers

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lightsail"
	"github.com/aws/aws-sdk-go-v2/service/lightsail/types"
)

type LightsailImage struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	MinPower int32  `json:"min_power"`
}

type LightsailPlan struct {
	Option
	CPUCount   int32   `json:"cpu_count"`
	RAMGB      float32 `json:"ram_gb"`
	DiskGB     int32   `json:"disk_gb"`
	TransferGB int32   `json:"transfer_gb"`
	Power      int32   `json:"power"`
}

type LightsailCatalog struct {
	Images []LightsailImage `json:"images"`
	Plans  []LightsailPlan  `json:"plans"`
}

type LightsailCreateRequest struct {
	Ref      string
	Zone     string
	Image    string
	Plan     string
	UserData string
	Token    string
}

type LightsailProvisioner interface {
	LightsailCatalog(ctx context.Context, region string) (LightsailCatalog, error)
	CreateLightsail(ctx context.Context, req LightsailCreateRequest) error
	OwnedLightsail(ctx context.Context, ref, token string) (AWSInstance, error)
}

const lightsailProvisionTag = "microserver:provision"

var ErrLightsailOwnership = errors.New("Lightsail instance name is already in use by another resource")
var lightsailInstanceLimit = regexp.MustCompile(`(?i)\bmaximum limit of Lightsail Instances\s*:\s*([0-9]+)\b`)

func (p *awsProvider) LightsailCatalog(ctx context.Context, region string) (LightsailCatalog, error) {
	catalog := LightsailCatalog{Images: []LightsailImage{}, Plans: []LightsailPlan{}}
	if p.typ != "aws_lightsail" {
		return catalog, ErrAWSAttachOnly
	}
	cfg, err := p.region(region)
	if err != nil {
		return catalog, err
	}
	client := lightsail.NewFromConfig(cfg)
	var token *string
	seen := map[string]bool{}
	for {
		page, err := client.GetBlueprints(ctx, &lightsail.GetBlueprintsInput{PageToken: token})
		if err != nil {
			return catalog, fmt.Errorf("read Lightsail images: %w", err)
		}
		for _, image := range page.Blueprints {
			id := aws.ToString(image.BlueprintId)
			// The panel installer needs Linux with systemd. The AWS platform also includes FreeBSD.
			if id == "" || !aws.ToBool(image.IsActive) || image.Type != types.BlueprintTypeOs ||
				image.Platform != types.InstancePlatformLinuxUnix || image.AppCategory != "" || strings.HasPrefix(id, "freebsd") {
				continue
			}
			catalog.Images = append(catalog.Images, LightsailImage{
				ID: id, Name: aws.ToString(image.Name), Version: aws.ToString(image.Version), MinPower: aws.ToInt32(image.MinPower),
			})
		}
		next := aws.ToString(page.NextPageToken)
		if next == "" {
			break
		}
		if seen[next] {
			return catalog, errors.New("Lightsail repeated an image pagination token")
		}
		seen[next], token = true, page.NextPageToken
	}

	token = nil
	clear(seen)
	for {
		page, err := client.GetBundles(ctx, &lightsail.GetBundlesInput{PageToken: token})
		if err != nil {
			return catalog, fmt.Errorf("read Lightsail plans: %w", err)
		}
		for _, bundle := range page.Bundles {
			id := aws.ToString(bundle.BundleId)
			if id == "" || !aws.ToBool(bundle.IsActive) || len(bundle.SupportedAppCategories) != 0 ||
				!slices.Contains(bundle.SupportedPlatforms, types.InstancePlatformLinuxUnix) ||
				(bundle.PublicIpv4AddressCount != nil && *bundle.PublicIpv4AddressCount == 0) || strings.Contains(id, "_ipv6") {
				continue
			}
			catalog.Plans = append(catalog.Plans, LightsailPlan{
				Option:   Option{ID: id, Name: aws.ToString(bundle.Name), PriceMonth: float64(aws.ToFloat32(bundle.Price))},
				CPUCount: aws.ToInt32(bundle.CpuCount), RAMGB: aws.ToFloat32(bundle.RamSizeInGb),
				DiskGB: aws.ToInt32(bundle.DiskSizeInGb), TransferGB: aws.ToInt32(bundle.TransferPerMonthInGb), Power: aws.ToInt32(bundle.Power),
			})
		}
		next := aws.ToString(page.NextPageToken)
		if next == "" {
			break
		}
		if seen[next] {
			return catalog, errors.New("Lightsail repeated a plan pagination token")
		}
		seen[next], token = true, page.NextPageToken
	}
	sort.SliceStable(catalog.Images, func(i, j int) bool { return catalog.Images[i].Name < catalog.Images[j].Name })
	sort.SliceStable(catalog.Plans, func(i, j int) bool { return catalog.Plans[i].PriceMonth < catalog.Plans[j].PriceMonth })
	return catalog, nil
}

func (p *awsProvider) CreateLightsail(ctx context.Context, req LightsailCreateRequest) error {
	if p.typ != "aws_lightsail" || req.Token == "" {
		return ErrAWSAttachOnly
	}
	cfg, name, err := p.target(req.Ref)
	if err != nil {
		return err
	}
	result, err := lightsail.NewFromConfig(cfg).CreateInstances(ctx, &lightsail.CreateInstancesInput{
		InstanceNames: []string{name}, AvailabilityZone: aws.String(req.Zone), BlueprintId: aws.String(req.Image), BundleId: aws.String(req.Plan),
		UserData: aws.String(req.UserData), IpAddressType: types.IpAddressTypeIpv4,
		Tags: []types.Tag{{Key: aws.String(lightsailProvisionTag), Value: aws.String(req.Token)}},
	})
	if err != nil {
		// CreateInstances also uses InvalidInputException for ordinary validation errors.
		var invalid *types.InvalidInputException
		if errors.As(err, &invalid) {
			if match := lightsailInstanceLimit.FindStringSubmatch(invalid.ErrorMessage()); match != nil {
				return fmt.Errorf("AWS ساخت سرور Lightsail در %s را به‌دلیل سهمیه رد کرد. سقف اعلام‌شده %s است. سهمیهٔ Instances را در AWS بررسی کنید و پس از رفع محدودیت، «ادامهٔ عملیات AWS» را بزنید: %w", cfg.Region, match[1], err)
			}
		}
		return err
	}
	for _, op := range result.Operations {
		if op.Status == types.OperationStatusFailed {
			return fmt.Errorf("Lightsail creation failed: %s %s", aws.ToString(op.ErrorCode), aws.ToString(op.ErrorDetails))
		}
	}
	return nil
}

func (p *awsProvider) OwnedLightsail(ctx context.Context, ref, token string) (AWSInstance, error) {
	if p.typ != "aws_lightsail" || token == "" {
		return AWSInstance{}, ErrLightsailOwnership
	}
	cfg, name, err := p.target(ref)
	if err != nil {
		return AWSInstance{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := lightsail.NewFromConfig(cfg).GetInstance(ctx, &lightsail.GetInstanceInput{InstanceName: aws.String(name)})
	if err != nil {
		return AWSInstance{}, awsInstanceError(err)
	}
	if result.Instance == nil {
		return AWSInstance{}, ErrNotFound
	}
	inst := lightsailInstance(*result.Instance, cfg.Region)
	for _, tag := range result.Instance.Tags {
		if inst.Ref == ref && inst.Identity != "" && aws.ToString(tag.Key) == lightsailProvisionTag && aws.ToString(tag.Value) == token {
			return inst, nil
		}
	}
	return AWSInstance{}, ErrLightsailOwnership
}
