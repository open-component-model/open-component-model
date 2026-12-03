package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// minPollInterval is the shortest time a remote scanner waits between two polls.
const minPollInterval = 2 * time.Second

// NewRemote returns the scanner service behind c as a [scan.Scanner] whose Scan blocks
// until the report is there. It is meant for callers without a queue; a caller with one
// uses [Client] directly and parks an accepted scan.
//
// When the service accepts a scan for later, Scan polls for the report as often as the
// service asks, at most every two seconds, until the report arrives or ctx ends. An
// answer of status 429 becomes an error matching [scan.ErrBusy], one of status 422 an
// error matching [scan.ErrUnsupported]; both still match the [*Error].
func NewRemote(c *Client) scan.Scanner {
	return &remote{client: c, minPollInterval: minPollInterval}
}

type remote struct {
	client          *Client
	minPollInterval time.Duration
}

func (r *remote) Capabilities(ctx context.Context) (scan.Capabilities, error) {
	capabilities, err := r.client.Capabilities(ctx)
	if err != nil {
		return scan.Capabilities{}, err
	}
	return *capabilities, nil
}

func (r *remote) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	report, accepted, err := r.client.Scan(ctx, req)
	polled := false
	for err == nil && report == nil {
		timer := time.NewTimer(max(accepted.RetryAfter, r.minPollInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("wait for scan %q: %w", accepted.ID, ctx.Err())
		case <-timer.C:
		}
		report, accepted, err = r.client.Poll(ctx, accepted.ID)
		polled = true
	}
	if err != nil {
		return nil, asScanError(err)
	}
	if polled {
		// A report that was polled for has not been checked against the request yet.
		if err := ValidateReport(report, &req.Target, nil); err != nil {
			return nil, fmt.Errorf("the scanner answered with an invalid report: %w", err)
		}
	}
	return report, nil
}

// asScanError adds the scan sentinel a scanner's answer stands for.
func asScanError(err error) error {
	var answer *Error
	if !errors.As(err, &answer) {
		return err
	}
	switch answer.Status {
	case http.StatusTooManyRequests:
		return fmt.Errorf("%w: %w", scan.ErrBusy, err)
	case http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %w", scan.ErrUnsupported, err)
	case http.StatusBadGateway:
		if answer.Code == CodeFetchFailed {
			return fmt.Errorf("%w: %w", scan.ErrFetch, err)
		}
		return err
	default:
		return err
	}
}
