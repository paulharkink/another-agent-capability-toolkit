package approvalconfig

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalprompt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
)

const LocalPort = "32843"

func DaemonStore(stateRoot string) Store {
	return Store{Directory: filepath.Join(stateRoot, "approval")}
}

func DefaultHelperStore() (Store, error) {
	root, err := os.UserConfigDir()
	if runtime.GOOS == "windows" && os.Getenv("LOCALAPPDATA") != "" {
		root, err = os.Getenv("LOCALAPPDATA"), nil
	}
	if err != nil {
		return Store{}, err
	}
	return Store{Directory: filepath.Join(root, "aact", "approval-helper")}, nil
}

func Attach(ctx context.Context, host *daemon.Host, store Store, key ed25519.PrivateKey) error {
	service, err := approval.NewService(ctx, key, func() ([]approval.Target, error) {
		peers, err := store.List()
		if err != nil {
			return nil, err
		}
		targets := make([]approval.Target, 0, len(peers))
		for _, peer := range peers {
			if peer.URL != "" {
				targets = append(targets, approval.Target{Label: peer.Label, Key: peer.Key, URL: peer.URL})
			}
		}
		return targets, nil
	}, nil)
	if err != nil {
		return err
	}
	return service.Register(host)
}

func ServeHelper(ctx context.Context, store Store, listener net.Listener, label, certFile, keyFile string, confirm ConfirmPairing) error {
	defer listener.Close()
	key, err := store.Key()
	if err != nil {
		return err
	}
	helper, err := approval.NewHelper(ctx, key, func(identity string) (approval.Peer, bool) {
		peers, err := store.List()
		if err == nil {
			for _, peer := range peers {
				if approval.KeyID(peer.Key) == identity {
					return approval.Peer{Key: peer.Key, Label: peer.Label}, true
				}
			}
		}
		return approval.Peer{}, false
	}, nativeOutcome)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle(approval.HelperPath, helper)
	if confirm != nil {
		handler := PairingHandler(ctx, store, key, label, confirm)
		mux.Handle(PairPath, handler)
		mux.Handle(PairPath+"/confirm", handler)
	}
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	if certFile != "" && keyFile != "" {
		err = server.ServeTLS(listener, certFile, keyFile)
	} else {
		err = server.Serve(listener)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func nativeOutcome(ctx context.Context, message string) approval.Outcome {
	outcome, _ := approvalprompt.Prompt(ctx, message)
	switch outcome {
	case approvalprompt.Approved:
		return approval.Approved
	case approvalprompt.Denied:
		return approval.Denied
	case approvalprompt.Cancelled:
		return approval.Cancelled
	case approvalprompt.Failed:
		return approval.Failed
	default:
		return approval.Unavailable
	}
}
