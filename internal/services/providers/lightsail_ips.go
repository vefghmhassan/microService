package providers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/lightsail"
	lightsailtypes "github.com/aws/aws-sdk-go-v2/service/lightsail/types"
)

type LightsailStaticIP struct {
	Name       string
	ARN        string
	Address    string
	AttachedTo string
}

type LightsailIPAction string

const (
	LightsailAllocateIP LightsailIPAction = "allocate"
	LightsailAttachIP   LightsailIPAction = "attach"
	LightsailDetachIP   LightsailIPAction = "detach"
	LightsailReleaseIP  LightsailIPAction = "release"
)

var ErrLightsailIPRejected = errors.New("Lightsail rejected the Static IP operation")
var ErrLightsailStaticIPQuota = errors.New("Lightsail Static IP quota reached")

type LightsailStaticIPs interface {
	AttachedStaticIP(ctx context.Context, ref, identity string) (LightsailStaticIP, error)
	GetStaticIP(ctx context.Context, ref, identity, name string) (LightsailStaticIP, error)
	ChangeStaticIP(ctx context.Context, ref, identity string, action LightsailIPAction, ip LightsailStaticIP) ([]string, error)
	StaticIPOperation(ctx context.Context, ref, identity, operationID string) (bool, error)
}

type LightsailIPInventory interface {
	ListStaticIPs(ctx context.Context, ref, identity string) ([]LightsailStaticIP, error)
}

func (p *awsProvider) lightsailInstanceClient(ref, identity string) (*lightsail.Client, string, arn.ARN, error) {
	cfg, instance, err := p.target(ref)
	if err != nil {
		return nil, "", arn.ARN{}, err
	}
	owner, err := arn.Parse(identity)
	if p.typ != "aws_lightsail" || err != nil || owner.Service != "lightsail" ||
		owner.Region != cfg.Region || owner.AccountID == "" || !strings.HasPrefix(owner.Resource, "Instance/") {
		return nil, "", arn.ARN{}, errors.New("invalid Lightsail instance identity")
	}
	return lightsail.NewFromConfig(cfg), instance, owner, nil
}

func readLightsailIP(row lightsailtypes.StaticIp, owner arn.ARN) (LightsailStaticIP, error) {
	ip := LightsailStaticIP{
		Name: aws.ToString(row.Name), ARN: aws.ToString(row.Arn), Address: aws.ToString(row.IpAddress),
		AttachedTo: aws.ToString(row.AttachedTo),
	}
	id, err := arn.Parse(ip.ARN)
	if err != nil || id.Partition != owner.Partition || id.Service != "lightsail" ||
		id.Region != owner.Region || id.AccountID != owner.AccountID || !strings.HasPrefix(id.Resource, "StaticIp/") ||
		ip.Name == "" || net.ParseIP(ip.Address).To4() == nil || row.IsAttached == nil || *row.IsAttached != (ip.AttachedTo != "") {
		return LightsailStaticIP{}, errors.New("invalid or incomplete Lightsail Static IP identity")
	}
	return ip, nil
}

func (p *awsProvider) AttachedStaticIP(ctx context.Context, ref, identity string) (LightsailStaticIP, error) {
	client, instance, owner, err := p.lightsailInstanceClient(ref, identity)
	if err != nil {
		return LightsailStaticIP{}, err
	}
	ips, err := listLightsailStaticIPs(ctx, client, owner, instance)
	if err != nil {
		return LightsailStaticIP{}, err
	}
	switch len(ips) {
	case 0:
		return LightsailStaticIP{}, ErrNotFound
	case 1:
		return ips[0], nil
	default:
		return LightsailStaticIP{}, errors.New("multiple Static IPs reported for one Lightsail instance")
	}
}

func (p *awsProvider) ListStaticIPs(ctx context.Context, ref, identity string) ([]LightsailStaticIP, error) {
	client, _, owner, err := p.lightsailInstanceClient(ref, identity)
	if err != nil {
		return nil, err
	}
	return listLightsailStaticIPs(ctx, client, owner, "")
}

func listLightsailStaticIPs(ctx context.Context, client *lightsail.Client, owner arn.ARN, instance string) ([]LightsailStaticIP, error) {
	var token *string
	seen := map[string]bool{}
	ips := []LightsailStaticIP{}
	for {
		page, err := client.GetStaticIps(ctx, &lightsail.GetStaticIpsInput{PageToken: token})
		if err != nil {
			return nil, awsInstanceError(err)
		}
		for _, row := range page.StaticIps {
			if instance != "" && aws.ToString(row.AttachedTo) != instance {
				continue
			}
			ip, err := readLightsailIP(row, owner)
			if err != nil {
				return nil, err
			}
			ips = append(ips, ip)
		}
		next := aws.ToString(page.NextPageToken)
		if next == "" {
			break
		}
		if seen[next] {
			return nil, errors.New("Lightsail repeated a Static IP pagination token")
		}
		seen[next], token = true, page.NextPageToken
	}
	return ips, nil
}

func (p *awsProvider) GetStaticIP(ctx context.Context, ref, identity, name string) (LightsailStaticIP, error) {
	client, _, owner, err := p.lightsailInstanceClient(ref, identity)
	if err != nil {
		return LightsailStaticIP{}, err
	}
	result, err := client.GetStaticIp(ctx, &lightsail.GetStaticIpInput{StaticIpName: aws.String(name)})
	if err != nil {
		return LightsailStaticIP{}, awsInstanceError(err)
	}
	if result.StaticIp == nil || aws.ToString(result.StaticIp.Name) != name {
		return LightsailStaticIP{}, errors.New("unexpected Static IP returned by Lightsail")
	}
	return readLightsailIP(*result.StaticIp, owner)
}

func (p *awsProvider) ChangeStaticIP(ctx context.Context, ref, identity string, action LightsailIPAction, ip LightsailStaticIP) ([]string, error) {
	client, instance, _, err := p.lightsailInstanceClient(ref, identity)
	if err != nil {
		return nil, err
	}
	var current AWSInstance
	if action != LightsailReleaseIP {
		current, err = p.Inspect(ctx, ref)
		if errors.Is(err, ErrNotFound) || (err == nil && (current.Identity != identity || current.Status != "running")) {
			return nil, fmt.Errorf("%w: the original Lightsail instance must be running", ErrLightsailIPRejected)
		}
		if err != nil {
			return nil, err
		}
	}
	if action != LightsailAllocateIP {
		actual, err := p.GetStaticIP(ctx, ref, identity, ip.Name)
		if errors.Is(err, ErrNotFound) && action == LightsailReleaseIP {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if ip.ARN == "" || actual.ARN != ip.ARN {
			return nil, fmt.Errorf("%w: Static IP identity changed", ErrLightsailIPRejected)
		}
		switch action {
		case LightsailAttachIP:
			if actual.AttachedTo == instance {
				return nil, nil
			}
			if actual.AttachedTo != "" {
				return nil, fmt.Errorf("%w: Static IP is attached to another instance", ErrLightsailIPRejected)
			}
			if current.StaticIPv4 && current.IPv4 != ip.Address {
				_, err := p.AttachedStaticIP(ctx, ref, identity)
				if err == nil {
					return nil, fmt.Errorf("%w: another Static IP is already attached to this Lightsail instance", ErrLightsailIPRejected)
				}
				if !errors.Is(err, ErrNotFound) {
					return nil, err
				}
			}
		case LightsailDetachIP:
			if actual.AttachedTo == "" {
				return nil, nil
			}
			if actual.AttachedTo != instance {
				return nil, fmt.Errorf("%w: Static IP is attached to another instance", ErrLightsailIPRejected)
			}
		case LightsailReleaseIP:
			if actual.AttachedTo != "" || (ip.Address != "" && actual.Address != ip.Address) {
				return nil, fmt.Errorf("%w: Static IP is attached or its address changed", ErrLightsailIPRejected)
			}
		}
	}

	// The caller checkpoints each request and reconciles the observed state.
	// Retrying a write in the SDK could replay a request with an unknown result.
	once := func(o *lightsail.Options) { o.Retryer = aws.NopRetryer{} }
	name := aws.String(ip.Name)
	var operations []lightsailtypes.Operation
	switch action {
	case LightsailAllocateIP:
		result, err := client.AllocateStaticIp(ctx, &lightsail.AllocateStaticIpInput{StaticIpName: name}, once)
		if err != nil {
			return nil, lightsailIPWriteError(err)
		}
		operations = result.Operations
	case LightsailAttachIP:
		result, err := client.AttachStaticIp(ctx, &lightsail.AttachStaticIpInput{StaticIpName: name, InstanceName: aws.String(instance)}, once)
		if err != nil {
			return nil, lightsailIPWriteError(err)
		}
		operations = result.Operations
	case LightsailDetachIP:
		result, err := client.DetachStaticIp(ctx, &lightsail.DetachStaticIpInput{StaticIpName: name}, once)
		if err != nil {
			return nil, lightsailIPWriteError(err)
		}
		operations = result.Operations
	case LightsailReleaseIP:
		result, err := client.ReleaseStaticIp(ctx, &lightsail.ReleaseStaticIpInput{StaticIpName: name}, once)
		if err != nil {
			return nil, lightsailIPWriteError(err)
		}
		operations = result.Operations
	default:
		return nil, errors.New("unknown Lightsail Static IP action")
	}
	var pending []string
	for _, op := range operations {
		done, err := lightsailIPOperationResult(op)
		if err != nil {
			return nil, err
		}
		if !done && aws.ToString(op.Id) != "" {
			pending = append(pending, *op.Id)
		}
	}
	return pending, nil
}

func (p *awsProvider) StaticIPOperation(ctx context.Context, ref, identity, operationID string) (bool, error) {
	client, _, _, err := p.lightsailInstanceClient(ref, identity)
	if err != nil {
		return false, err
	}
	result, err := client.GetOperation(ctx, &lightsail.GetOperationInput{OperationId: aws.String(operationID)})
	if err != nil {
		return false, awsInstanceError(err)
	}
	if result.Operation == nil || aws.ToString(result.Operation.Id) != operationID {
		return false, errors.New("unexpected Static IP operation returned by Lightsail")
	}
	return lightsailIPOperationResult(*result.Operation)
}

func lightsailIPOperationResult(op lightsailtypes.Operation) (bool, error) {
	switch op.Status {
	case lightsailtypes.OperationStatusFailed:
		details := aws.ToString(op.ErrorDetails)
		err := fmt.Errorf("%w: %s %s", ErrLightsailIPRejected, aws.ToString(op.ErrorCode), details)
		return false, lightsailIPQuotaError(err, details)
	case lightsailtypes.OperationStatusCompleted, lightsailtypes.OperationStatusSucceeded:
		return true, nil
	default:
		return false, nil
	}
}

func lightsailIPWriteError(err error) error {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		status := response.HTTPStatusCode()
		if status >= 400 && status < 500 && status != 408 && status != 409 {
			return lightsailIPQuotaError(fmt.Errorf("%w: %w", ErrLightsailIPRejected, err), err.Error())
		}
	}
	return err
}

func lightsailIPQuotaError(err error, details string) error {
	if strings.Contains(strings.ToLower(details), "maximum number of static ips") {
		return fmt.Errorf("%w: %w", ErrLightsailStaticIPQuota, err)
	}
	return err
}
