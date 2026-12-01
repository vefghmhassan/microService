package providers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lightsail"
	"github.com/aws/aws-sdk-go-v2/service/lightsail/types"
)

const LightsailPublicIPv4 = "0.0.0.0/0"

type LightsailFirewallRule struct {
	FromPort int      `json:"from_port"`
	ToPort   int      `json:"to_port"`
	Protocol string   `json:"protocol"`
	State    string   `json:"state"`
	IPv4     []string `json:"ipv4,omitempty"`
	IPv6     []string `json:"ipv6,omitempty"`
	Aliases  []string `json:"aliases,omitempty"`
}

type LightsailFirewall interface {
	FirewallRules(ctx context.Context, ref, identity string) ([]LightsailFirewallRule, error)
	OpenIPv4Port(ctx context.Context, ref, identity, protocol string, port int) error
}

func (p *awsProvider) lightsailFirewallTarget(ctx context.Context, ref, identity string) (*lightsail.Client, string, error) {
	client, instance, _, err := p.lightsailInstanceClient(ref, identity)
	if err != nil {
		return nil, "", err
	}
	current, err := p.Inspect(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	if current.Ref != ref || current.Identity != identity {
		return nil, "", errors.New("AWS instance identity changed")
	}
	return client, instance, nil
}

func (p *awsProvider) FirewallRules(ctx context.Context, ref, identity string) ([]LightsailFirewallRule, error) {
	client, instance, err := p.lightsailFirewallTarget(ctx, ref, identity)
	if err != nil {
		return nil, err
	}
	result, err := client.GetInstancePortStates(ctx, &lightsail.GetInstancePortStatesInput{
		InstanceName: aws.String(instance),
	})
	if err != nil {
		return nil, awsInstanceError(err)
	}
	rules := make([]LightsailFirewallRule, 0, len(result.PortStates))
	for _, rule := range result.PortStates {
		rules = append(rules, LightsailFirewallRule{
			FromPort: int(rule.FromPort), ToPort: int(rule.ToPort),
			Protocol: strings.ToLower(string(rule.Protocol)), State: strings.ToLower(string(rule.State)),
			IPv4: rule.Cidrs, IPv6: rule.Ipv6Cidrs, Aliases: rule.CidrListAliases,
		})
	}
	return rules, nil
}

func (p *awsProvider) OpenIPv4Port(ctx context.Context, ref, identity, protocol string, port int) error {
	if port < 1 || port > 65535 || (protocol != "tcp" && protocol != "udp") {
		return errors.New("invalid Lightsail firewall port or protocol")
	}
	client, instance, err := p.lightsailFirewallTarget(ctx, ref, identity)
	if err != nil {
		return err
	}
	// Reconcile against a fresh read before retrying an ambiguous write.
	result, err := client.OpenInstancePublicPorts(ctx, &lightsail.OpenInstancePublicPortsInput{
		InstanceName: aws.String(instance),
		PortInfo: &types.PortInfo{
			FromPort: int32(port), ToPort: int32(port), Protocol: types.NetworkProtocol(protocol),
			Cidrs: []string{LightsailPublicIPv4}, Ipv6Cidrs: []string{},
		},
	}, func(o *lightsail.Options) { o.Retryer = aws.NopRetryer{} })
	if err != nil {
		return awsInstanceError(err)
	}
	if result.Operation == nil {
		return errors.New("Lightsail did not return a firewall operation")
	}
	op := result.Operation
	if op.Status == types.OperationStatusFailed || aws.ToString(op.ErrorCode) != "" || aws.ToString(op.ErrorDetails) != "" {
		return fmt.Errorf("Lightsail firewall operation failed: %s %s", aws.ToString(op.ErrorCode), aws.ToString(op.ErrorDetails))
	}
	return nil
}
