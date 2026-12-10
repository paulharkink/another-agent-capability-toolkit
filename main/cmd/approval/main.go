// Command approval requests native verification using the private AACT handoff.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: approval \"Description of the operation\"")
		return 1
	}
	file, err := os.Open(vault.ContainerHandoffPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "AACT approval handoff is unavailable")
		return 1
	}
	handoff, err := vault.ReadContainerHandoff(file)
	_ = file.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, "AACT approval handoff is invalid")
		return 1
	}
	client, err := approval.NewClient(handoff.APIAddress, handoff.Certificate, handoff.Token)
	if err != nil {
		fmt.Fprintln(os.Stderr, "AACT approval handoff is invalid")
		return 1
	}
	input := approval.Request{ID: approval.NewRequestID(), Description: args[0]}
	// Even an interrupted first response may have left an active prompt.
	// Retrying the same ID recovers it without asking for a second prompt.
	snapshot, err := retry(ctx, func(call context.Context) (approval.Snapshot, error) {
		return client.Submit(call, input)
	})
	seen := 0
	for err == nil {
		for index, update := range snapshot.Updates {
			if index < seen {
				continue
			}
			fmt.Fprintf(os.Stderr, "Approval helper %s disconnected.", update.Helper)
			if update.Reason == approval.IdentityMismatch {
				fmt.Fprint(os.Stderr, " Its identity no longer matches the pairing.")
			}
			if len(update.Remaining) > 0 {
				fmt.Fprintf(os.Stderr, " Still waiting on %s.", strings.Join(update.Remaining, ", "))
			}
			fmt.Fprintln(os.Stderr)
		}
		seen = len(snapshot.Updates)
		if snapshot.Outcome != approval.Pending {
			return outcomeExit(snapshot.Outcome)
		}
		snapshot, err = retry(ctx, func(call context.Context) (approval.Snapshot, error) {
			return client.Wait(call, input.ID, snapshot.Revision)
		})
	}
	if ctx.Err() != nil {
		cancelContext, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_, _ = client.Cancel(cancelContext, input.ID)
		return outcomeExit(approval.Cancelled)
	}
	if approval.StatusCode(err) == 0 {
		return outcomeExit(approval.Unavailable)
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func retry(ctx context.Context, call func(context.Context) (approval.Snapshot, error)) (approval.Snapshot, error) {
	for {
		snapshot, err := call(ctx)
		var verification *tls.CertificateVerificationError
		if err == nil || approval.StatusCode(err) != 0 || errors.As(err, &verification) || ctx.Err() != nil {
			return snapshot, err
		}
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return approval.Snapshot{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func outcomeExit(outcome approval.Outcome) int {
	if outcome != approval.Approved {
		fmt.Fprintf(os.Stderr, "Approval ended: %s\n", outcome)
	}
	switch outcome {
	case approval.Approved:
		return 0
	case approval.Denied:
		return 2
	case approval.Failed:
		return 3
	case approval.Unavailable:
		return 4
	case approval.Cancelled:
		return 5
	case approval.TimedOut:
		return 6
	case approval.IdentityMismatch:
		return 7
	default:
		return 1
	}
}
