package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalconfig"
)

func TestRemoteApprovalPairingRequiresMatchingOperatorConfirmation(t *testing.T) {
	for _, allow := range []bool{false, true} {
		name := "declined"
		if allow {
			name = "approved"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			root := t.TempDir()
			daemon := approvalconfig.DaemonStore(root)
			helper := approvalconfig.Store{Directory: filepath.Join(root, "helper")}
			dk, err := daemon.Key()
			if err != nil {
				t.Fatal(err)
			}
			hk, err := helper.Key()
			if err != nil {
				t.Fatal(err)
			}
			helperCode := make(chan string, 1)
			endpoint := httptest.NewServer(approvalconfig.PairingHandler(ctx, helper, hk, "fixture helper", func(_ context.Context, label, code string) bool {
				helperCode <- code
				return allow && label == "fixture daemon"
			}))
			defer endpoint.Close()
			pairing, err := approvalconfig.Pair(ctx, dk, endpoint.URL, "fixture daemon", func(ctx context.Context, label, code string) bool {
				select {
				case other := <-helperCode:
					return len(code) > 10 && code == other && label == "fixture helper"
				case <-ctx.Done():
					return false
				}
			})
			peers, listErr := helper.List()
			if listErr != nil {
				t.Fatal(listErr)
			}
			if !allow {
				if err == nil || len(peers) != 0 {
					t.Fatal("declining a matching code persisted trust")
				}
				return
			}
			if err != nil || len(peers) != 1 {
				t.Fatalf("matching code did not establish trust: %v", err)
			}
			if !bytes.Equal(peers[0].Key, dk.Public().(ed25519.PublicKey)) || !bytes.Equal(pairing.Key, hk.Public().(ed25519.PublicKey)) ||
				pairing.URL != endpoint.URL {
				t.Fatal("pairing did not bind the two actual public keys and selected address")
			}
			if err := helper.Remove(peers[0].ID()); err != nil {
				t.Fatal(err)
			}
			if peers, err := helper.List(); err != nil || len(peers) != 0 {
				t.Fatalf("removed pairing is still trusted: %v", err)
			}
			if _, err := os.Stat(filepath.Join(helper.Directory, "identity")); err != nil {
				t.Fatal("revocation removed the helper's persistent identity")
			}
		})
	}
}

func TestRemoteApprovalPairingRequiresSignedCommitReceipt(t *testing.T) {
	for _, outcome := range []string{"unsigned", "forged", "dropped", "empty receipt"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			root := t.TempDir()
			daemon := approvalconfig.DaemonStore(root)
			helper := approvalconfig.Store{Directory: filepath.Join(root, "helper")}
			dk, err := daemon.Key()
			if err != nil {
				t.Fatal(err)
			}
			hk, err := helper.Key()
			if err != nil {
				t.Fatal(err)
			}
			handler := approvalconfig.PairingHandler(ctx, helper, hk, "fixture helper", func(context.Context, string, string) bool { return true })
			var firstAttempt atomic.Bool
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != approvalconfig.PairPath+"/confirm" {
					handler.ServeHTTP(w, r)
					return
				}
				switch outcome {
				case "unsigned":
					w.WriteHeader(http.StatusNoContent)
				case "forged":
					// A daemon confirmation has the right transcript ID and a
					// signature, but only the helper can sign the receipt.
					_, _ = io.Copy(w, r.Body)
				case "dropped", "empty receipt":
					if firstAttempt.CompareAndSwap(false, true) {
						handler.ServeHTTP(httptest.NewRecorder(), r)
						if outcome == "empty receipt" {
							w.WriteHeader(http.StatusOK)
							return
						}
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
						return
					}
					handler.ServeHTTP(w, r)
				}
			}))
			defer endpoint.Close()
			pairing, err := approvalconfig.Pair(ctx, dk, endpoint.URL, "fixture daemon", func(context.Context, string, string) bool { return true })
			peers, listErr := helper.List()
			if listErr != nil {
				t.Fatal(listErr)
			}
			if outcome == "dropped" || outcome == "empty receipt" {
				if err != nil || len(peers) != 1 || !bytes.Equal(pairing.Key, hk.Public().(ed25519.PublicKey)) {
					t.Fatalf("confirmation did not resume after the helper saved and lost its reply: %v", err)
				}
			} else if err == nil || len(peers) != 0 {
				t.Fatalf("accepted %s confirmation: pairing error %v, saved peers %d", outcome, err, len(peers))
			}
		})
	}
}
