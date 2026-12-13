package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

const lightsailIPRequestWindow = 2 * time.Minute

type lightsailIPRequest struct {
	Action providers.LightsailIPAction
	Name   string
	SentAt time.Time
	IDs    []string
}

func (o *Orchestrator) changeLightsailIP(ctx context.Context, api providers.LightsailStaticIPs, s *models.Server, op *awsOperation, action providers.LightsailIPAction, ip *providers.LightsailStaticIP) error {
	ctx, cancel := context.WithTimeout(ctx, lightsailIPRequestWindow)
	defer cancel()
	_, instance, _ := strings.Cut(s.ProviderRef, "/")
	state := op.Lightsail
	sent := false
	for {
		actual, found, done, err := observeLightsailIP(ctx, api, s, instance, action, *ip)
		if err != nil {
			return err
		}
		if done {
			if found {
				*ip = actual
				if action == providers.LightsailAllocateIP || action == providers.LightsailAttachIP {
					if err := o.rememberLightsailIP(s, actual, action == providers.LightsailAttachIP); err != nil {
						return err
					}
				}
			}
			state.Request = nil
			return o.checkpointAWS(o.DB, s, op)
		}

		request := state.Request
		if request != nil && (request.Action != action || request.Name != ip.Name) {
			return errors.New("a different Lightsail Static IP request is still pending")
		}
		if !sent && (request == nil || (len(request.IDs) == 0 && time.Since(request.SentAt) >= lightsailIPRequestWindow)) {
			// Remember the intent before the write. If the worker stops before
			// it gets an operation ID, the next worker checks the same resource.
			state.Request = &lightsailIPRequest{Action: action, Name: ip.Name, SentAt: time.Now()}
			if err := o.checkpointAWS(o.DB, s, op); err != nil {
				return err
			}
			sent = true
			ids, err := api.ChangeStaticIP(ctx, s.ProviderRef, s.AWSIdentity, action, *ip)
			if err != nil {
				return o.lightsailRequestError(s, op, err)
			}
			state.Request.IDs = ids
			if err := o.checkpointAWS(o.DB, s, op); err != nil {
				return err
			}
		} else {
			for _, id := range request.IDs {
				_, err := api.StaticIPOperation(ctx, s.ProviderRef, s.AWSIdentity, id)
				if err != nil && !errors.Is(err, providers.ErrNotFound) {
					return o.lightsailRequestError(s, op, err)
				}
			}
		}
		if err := sleep(ctx, min(3*time.Second, o.RetryDelay)); err != nil {
			return fmt.Errorf("waiting for Lightsail to confirm %s of %s: %w", action, ip.Name, err)
		}
	}
}

func (o *Orchestrator) lightsailRequestError(s *models.Server, op *awsOperation, err error) error {
	// An uncertain response keeps the journal intact. Only an explicit AWS
	// rejection allows the caller to change direction or retry the write.
	if errors.Is(err, providers.ErrLightsailIPRejected) {
		op.Lightsail.Request = nil
		if saveErr := o.checkpointAWS(o.DB, s, op); saveErr != nil {
			return fmt.Errorf("could not checkpoint rejected Lightsail request: %w", saveErr)
		}
	}
	return err
}

func observeLightsailIP(ctx context.Context, api providers.LightsailStaticIPs, s *models.Server, instance string, action providers.LightsailIPAction, ip providers.LightsailStaticIP) (actual providers.LightsailStaticIP, found, done bool, err error) {
	actual, err = api.GetStaticIP(ctx, s.ProviderRef, s.AWSIdentity, ip.Name)
	if errors.Is(err, providers.ErrNotFound) {
		switch action {
		case providers.LightsailAllocateIP:
			return actual, false, false, nil
		case providers.LightsailReleaseIP:
			return actual, false, true, nil
		}
	}
	if err != nil {
		return actual, false, false, err
	}
	if ip.ARN != "" && actual.ARN != ip.ARN {
		return actual, true, false, errors.New("Lightsail Static IP identity changed")
	}
	if actual.AttachedTo != "" && actual.AttachedTo != instance {
		return actual, true, false, errors.New("Lightsail Static IP is attached to another instance")
	}
	switch action {
	case providers.LightsailAllocateIP, providers.LightsailDetachIP:
		done = actual.AttachedTo == ""
	case providers.LightsailAttachIP:
		done = actual.AttachedTo == instance
	}
	return actual, true, done, nil
}
