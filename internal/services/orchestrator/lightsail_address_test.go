package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

type lightsailAddressReadMock struct {
	*mockLightsailIPs
	instanceErrors []error
	staticIPErrors []error
	instanceReads  int
	staticIPReads  int
}

func (m *lightsailAddressReadMock) Inspect(ctx context.Context, ref string) (providers.AWSInstance, error) {
	m.instanceReads++
	if len(m.instanceErrors) > 0 {
		err := m.instanceErrors[0]
		m.instanceErrors = m.instanceErrors[1:]
		return providers.AWSInstance{}, err
	}
	return m.mockLightsailIPs.Inspect(ctx, ref)
}

func (m *lightsailAddressReadMock) GetStaticIP(ctx context.Context, ref, identity, name string) (providers.LightsailStaticIP, error) {
	m.staticIPReads++
	if len(m.staticIPErrors) > 0 {
		err := m.staticIPErrors[0]
		m.staticIPErrors = m.staticIPErrors[1:]
		return providers.LightsailStaticIP{}, err
	}
	return m.mockLightsailIPs.GetStaticIP(ctx, ref, identity, name)
}

func TestLightsailAddressWaitRetriesReadTimeouts(t *testing.T) {
	for _, static := range []bool{false, true} {
		t.Run(fmt.Sprintf("static=%t", static), func(t *testing.T) {
			const ref = "us-east-1/instance"
			const ip = "198.51.100.22"
			s := &models.Server{ProviderRef: ref, AWSIdentity: "instance-arn"}
			m := &lightsailAddressReadMock{mockLightsailIPs: &mockLightsailIPs{
				mockAWS: &mockAWS{instances: map[string]providers.AWSInstance{ref: {
					Identity: s.AWSIdentity, StaticIPv4: static, Instance: providers.Instance{Status: "running", IPv4: ip},
				}}}, ips: map[string]providers.LightsailStaticIP{},
			}}
			m.instanceErrors = []error{fmt.Errorf("Lightsail GetInstance: %w", context.DeadlineExceeded), context.DeadlineExceeded}
			var expected providers.LightsailStaticIP
			wantInstanceReads, wantStaticIPReads := 3, 0
			if static {
				expected = providers.LightsailStaticIP{Name: "restored", ARN: "ip-arn", Address: ip, AttachedTo: "instance"}
				m.ips[expected.Name] = expected
				m.staticIPErrors = []error{fmt.Errorf("Lightsail GetStaticIp: %w", context.DeadlineExceeded)}
				wantInstanceReads, wantStaticIPReads = 4, 2
			}
			o := &Orchestrator{RetryDelay: time.Millisecond}
			inst, err := o.awaitLightsailIPv4(context.Background(), m, m, s, expected)
			if err != nil || inst.IPv4 != ip || inst.StaticIPv4 != static || m.instanceReads != wantInstanceReads || m.staticIPReads != wantStaticIPReads {
				t.Fatalf("wait result: %+v, %v; instance reads %d, static IP reads %d", inst, err, m.instanceReads, m.staticIPReads)
			}
		})
	}
}

func TestLightsailAddressWaitStopsOnPermanentErrorOrCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr error
		cancel  bool
		want    error
		reads   int
	}{
		{"missing instance", providers.ErrNotFound, false, providers.ErrNotFound, 1},
		{"canceled", context.DeadlineExceeded, true, context.Canceled, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			m := &lightsailAddressReadMock{instanceErrors: []error{tc.readErr}}
			o := &Orchestrator{RetryDelay: time.Millisecond}
			_, err := o.awaitLightsailIPv4(ctx, m, m, &models.Server{}, providers.LightsailStaticIP{})
			if !errors.Is(err, tc.want) || m.instanceReads != tc.reads {
				t.Fatalf("wait returned %v after %d reads, want %v", err, m.instanceReads, tc.want)
			}
		})
	}
}
