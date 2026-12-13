package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"gorm.io/gorm/clause"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

var ErrAWSIPConflict = errors.New("آدرس برای آزادسازی در دسترس نیست")

type AWSIPRow struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Address        string `json:"address"`
	Status         string `json:"status"`
	CanRelease     bool   `json:"can_release"`
	ReleasePending bool   `json:"release_pending"`
	BlockedReason  string `json:"blocked_reason,omitempty"`
}

type AWSIPInventory struct {
	AccountName    string     `json:"account_name"`
	AWSAccountID   string     `json:"aws_account_id"`
	Region         string     `json:"region"`
	CurrentIPv4    string     `json:"current_ipv4"`
	Attached       []AWSIPRow `json:"attached_ips"`
	Detached       []AWSIPRow `json:"detached_ips"`
	AccountUnknown []AWSIPRow `json:"account_detached_ips"`
}

func awsIPConflict(reason string) error {
	return fmt.Errorf("%w: %s", ErrAWSIPConflict, reason)
}

func lightsailIPMatchesOwner(owner arn.ARN, ipARN string) bool {
	parsed, err := arn.Parse(ipARN)
	return err == nil && owner.Service == "lightsail" && owner.AccountID != "" && owner.Region != "" &&
		parsed.Partition == owner.Partition && parsed.Service == owner.Service && parsed.Region == owner.Region &&
		parsed.AccountID == owner.AccountID && strings.HasPrefix(parsed.Resource, "StaticIp/") && len(parsed.Resource) > len("StaticIp/")
}

func validIPv4(address string) bool {
	ip, err := netip.ParseAddr(address)
	return err == nil && ip.Is4()
}

func awsIPServer(s *models.Server) (arn.ARN, string, error) {
	if !s.IsAWS() || s.ProviderAccount == nil || !s.ProviderAccount.Enabled || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return arn.ARN{}, "", awsIPConflict("سرور یا حساب AWS در دسترس نیست")
	}
	owner, err := arn.Parse(s.AWSIdentity)
	region, name, ok := strings.Cut(s.ProviderRef, "/")
	if err != nil || !ok || region == "" || region != owner.Region || (s.Region != "" && s.Region != region) ||
		owner.Partition == "" || owner.AccountID == "" || name == "" || strings.Contains(name, "/") {
		return arn.ARN{}, "", awsIPConflict("هویت ثبت‌شدهٔ نمونهٔ AWS معتبر نیست")
	}
	switch s.ProviderAccount.Type {
	case "aws_lightsail":
		if owner.Service != "lightsail" || !strings.HasPrefix(owner.Resource, "Instance/") || len(owner.Resource) == len("Instance/") {
			return arn.ARN{}, "", awsIPConflict("هویت ثبت‌شدهٔ نمونهٔ Lightsail معتبر نیست")
		}
	case "aws_ec2":
		if owner.Service != "ec2" || owner.Resource != "instance/"+name {
			return arn.ARN{}, "", awsIPConflict("هویت ثبت‌شدهٔ نمونهٔ EC2 معتبر نیست")
		}
	}
	return owner, name, nil
}

func inspectAWSIPServer(ctx context.Context, life providers.AWSLifecycle, s *models.Server, owner arn.ARN) (providers.AWSInstance, error) {
	instance, err := life.Inspect(ctx, s.ProviderRef)
	if err != nil {
		return providers.AWSInstance{}, err
	}
	if instance.Ref != s.ProviderRef || instance.Identity != s.AWSIdentity || instance.Region != owner.Region {
		return providers.AWSInstance{}, awsIPConflict("حساب، Region یا هویت نمونهٔ AWS تغییر کرده است")
	}
	return instance, nil
}

// Only the rotation path records new evidence. An allocation is already
// attributed to its requesting instance. Only a verified attachment can
// change the owner of an existing ARN.
func (o *Orchestrator) rememberLightsailIP(s *models.Server, ip providers.LightsailStaticIP, attached bool) error {
	owner, instance, err := awsIPServer(s)
	if err != nil || !lightsailIPMatchesOwner(owner, ip.ARN) || !validIPv4(ip.Address) || ip.Name == "" ||
		(attached && ip.AttachedTo != instance) || (!attached && ip.AttachedTo != "") {
		return nil
	}
	conflict := clause.OnConflict{Columns: []clause.Column{{Name: "arn"}}, DoNothing: true}
	if attached {
		conflict.DoNothing = false
		conflict.DoUpdates = clause.AssignmentColumns([]string{"instance_arn"})
		conflict.Where = clause.Where{Exprs: []clause.Expression{
			clause.Expr{SQL: "lightsail_ip_links.name = excluded.name AND lightsail_ip_links.address = excluded.address"},
		}}
	}
	link := models.LightsailIPLink{ARN: ip.ARN, InstanceARN: s.AWSIdentity, Name: ip.Name, Address: ip.Address}
	return o.DB.Clauses(conflict).Create(&link).Error
}

// The pre-ledger fields were written after a successful managed attachment,
// or during the checkpointed rotation of this exact instance.
func legacyLightsailIP(s *models.Server, instance string, ip providers.LightsailStaticIP) bool {
	if s.LightsailStaticIPARN == ip.ARN && s.LightsailStaticIPName == ip.Name {
		return true
	}
	var op awsOperation
	if json.Unmarshal([]byte(s.AWSOperation), &op) != nil || op.Lightsail == nil {
		return false
	}
	rot := op.Lightsail
	match := func(old providers.LightsailStaticIP) bool {
		return old.ARN == ip.ARN && old.Name == ip.Name && (old.Address == "" || old.Address == ip.Address)
	}
	return (match(rot.Original) && rot.Original.Address != "" && rot.Original.AttachedTo == instance) ||
		(match(rot.Candidate) && rot.Candidate.Address != "") || match(rot.ManagedBefore)
}

func (o *Orchestrator) ReadAWSIPs(ctx context.Context, s *models.Server) (*AWSIPInventory, error) {
	owner, instanceName, err := awsIPServer(s)
	if err != nil {
		return nil, err
	}
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return nil, err
	}
	instance, err := inspectAWSIPServer(ctx, life, s, owner)
	if err != nil {
		return nil, err
	}
	out := &AWSIPInventory{
		AccountName: s.ProviderAccount.Name, AWSAccountID: owner.AccountID, Region: owner.Region, CurrentIPv4: instance.IPv4,
		Attached: []AWSIPRow{}, Detached: []AWSIPRow{}, AccountUnknown: []AWSIPRow{},
	}
	if s.ProviderAccount.Type == "aws_ec2" {
		api, ok := life.(providers.EC2IPInventory)
		if !ok {
			return nil, errors.New("EC2 Elastic IP inventory is unavailable")
		}
		addresses, err := api.ListElasticAddresses(ctx, instance)
		if err != nil {
			return nil, err
		}
		for _, ip := range addresses {
			row := AWSIPRow{ID: ip.AllocationID, Name: ip.AllocationID, Address: ip.Address, Status: "detached"}
			switch {
			case ip.OnInstance:
				row.Status = "attached"
				out.Attached = append(out.Attached, row)
			case !ip.Associated:
				out.AccountUnknown = append(out.AccountUnknown, row)
			}
		}
		return out, nil
	}

	api, ok := life.(providers.LightsailIPInventory)
	if !ok {
		return nil, errors.New("Lightsail Static IP inventory is unavailable")
	}
	addresses, err := api.ListStaticIPs(ctx, s.ProviderRef, s.AWSIdentity)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(addresses))
	for _, ip := range addresses {
		ids = append(ids, ip.ARN)
	}
	var links []models.LightsailIPLink
	if len(ids) != 0 {
		if err := o.DB.WithContext(ctx).Where("arn IN ?", ids).Find(&links).Error; err != nil {
			return nil, err
		}
	}
	history := make(map[string]models.LightsailIPLink, len(links))
	for _, link := range links {
		history[link.ARN] = link
	}
	serverBusy, accountBusy := o.lightsailReleaseConflict(s, 0, false), o.lightsailReleaseConflict(s, 0, true)
	for _, busy := range []error{serverBusy, accountBusy} {
		if busy != nil && !errors.Is(busy, ErrAWSIPConflict) {
			return nil, busy
		}
	}
	seen := map[string]bool{}
	for _, ip := range addresses {
		if !lightsailIPMatchesOwner(owner, ip.ARN) || !validIPv4(ip.Address) || ip.Name == "" || seen[ip.ARN] {
			return nil, errors.New("invalid or duplicate Lightsail Static IP in AWS inventory")
		}
		seen[ip.ARN] = true
		row := AWSIPRow{ID: ip.ARN, Name: ip.Name, Address: ip.Address, Status: "detached"}
		if ip.AttachedTo != "" {
			if ip.AttachedTo == instanceName {
				row.Status = "attached"
				out.Attached = append(out.Attached, row)
			}
			continue
		}
		link, known := history[ip.ARN]
		owned := known && link.InstanceARN == s.AWSIdentity && link.Name == ip.Name && link.Address == ip.Address
		if !known {
			owned = legacyLightsailIP(s, instanceName, ip)
		}
		busy := serverBusy
		if !owned {
			busy = accountBusy
			switch {
			case known && (link.InstanceARN != "" || link.Name != ip.Name || link.Address != ip.Address):
				busy = awsIPConflict("این IP به سابقهٔ سرور دیگری تعلق دارد یا هویت ثبت‌شدهٔ آن تغییر کرده است")
			case busy == nil && !link.ReleaseRequested:
				busy = o.accountStaticIPConflict(owner, ip)
				if busy != nil && !errors.Is(busy, ErrAWSIPConflict) {
					return nil, busy
				}
			}
		}
		row.ReleasePending = link.ReleaseRequested
		switch {
		case busy != nil:
			row.BlockedReason = busy.Error()
		case row.ReleasePending:
			// A pending request can be checked without sending another release.
		case ip.Address == instance.IPv4:
			row.BlockedReason = "این آدرس هنوز IP فعلی نمونه در AWS است"
		default:
			inUse, err := o.lightsailIPInUse(ctx, ip.Address)
			if err != nil {
				return nil, err
			}
			row.CanRelease = !inUse
			if inUse {
				row.BlockedReason = "این آدرس هنوز در پنل یا انتشارهای ثبت‌شده استفاده می‌شود"
			}
		}
		if owned {
			out.Detached = append(out.Detached, row)
		} else {
			out.AccountUnknown = append(out.AccountUnknown, row)
		}
	}
	for _, rows := range [][]AWSIPRow{out.Attached, out.Detached, out.AccountUnknown} {
		slices.SortFunc(rows, func(a, b AWSIPRow) int { return strings.Compare(a.Address, b.Address) })
	}
	return out, nil
}

func (o *Orchestrator) lightsailIPInUse(ctx context.Context, address string) (bool, error) {
	var count int64
	db := o.DB.WithContext(ctx)
	// UploadedIP retains the old address until moving or removing publication
	// succeeds. Pending cleanup still represents a possibly live publication.
	if err := db.Model(&models.Server{}).Where("uploaded_ip = ? OR (status <> ? AND (ipv4 = ? OR hostname = ? OR cdn_hostname = ?))",
		address, models.ServerDeleted, address, address, address).Count(&count).Error; err != nil || count != 0 {
		return count != 0, err
	}
	err := db.Model(&models.PanelCleanup{}).Where("address = ?", address).Count(&count).Error
	return count != 0, err
}
