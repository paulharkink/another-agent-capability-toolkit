package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalconfig"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

func runLocalApprovalHelper(ctx context.Context) error {
	store, err := approvalconfig.DefaultHelperStore()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", approvalconfig.LocalListen())
	if err != nil {
		return err
	}
	return approvalconfig.ServeHelper(ctx, store, listener, approvalconfig.Label(), "", "", nil)
}

func runApprovalCommand(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: aact approval helper|pair|local|status|address|unpair")
	}
	action := args[0]
	flags := flag.NewFlagSet("aact approval "+action, flag.ContinueOnError)
	flags.SetOutput(errOut)
	defaultRoot := state.DefaultRoot(runtime.GOOS, homeDirectory(), os.Getenv)
	root := flags.String("state-dir", defaultRoot, "AACT daemon state directory")
	address := flags.String("address", "", "helper HTTP(S) origin")
	label := flags.String("label", "", "pairing display name")
	listen := flags.String("listen", approvalconfig.LocalListen(), "helper listen IP and port")
	tlsCert := flags.String("tls-cert", "", "helper HTTPS certificate file")
	tlsKey := flags.String("tls-key", "", "helper HTTPS private key file")
	pairMode := flags.Bool("pair", false, "let the helper accept one pairing attempt")
	helperState := flags.String("helper-state", "", "helper identity and trust directory")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	store := approvalconfig.DaemonStore(*root)
	if action == "helper" || *helperState != "" {
		switch {
		case *helperState != "":
			store = approvalconfig.Store{Directory: *helperState}
		default:
			var err error
			store, err = approvalconfig.DefaultHelperStore()
			if err != nil {
				return err
			}
		}
	}
	switch action {
	case "helper":
		if flags.NArg() != 0 || (*tlsCert == "") != (*tlsKey == "") {
			return errors.New("usage: aact approval helper [--listen IP:PORT] [--pair] [--tls-cert FILE --tls-key FILE]")
		}
		display := *label
		if display == "" {
			display = approvalconfig.Label()
		}
		if !approvalconfig.SafeLabel(display) {
			return errors.New("invalid helper label")
		}
		var confirm approvalconfig.ConfirmPairing
		if *pairMode {
			confirm = terminalPairConfirmation(in, errOut)
		}
		listener, err := net.Listen("tcp", *listen)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Approval helper listening on %s\n", listener.Addr())
		return approvalconfig.ServeHelper(ctx, store, listener, display, *tlsCert, *tlsKey, confirm)
	case "local":
		if flags.NArg() != 0 || *helperState != "" {
			return errors.New("usage: aact approval local [--state-dir DIRECTORY]")
		}
		key, err := store.Key()
		if err != nil {
			return err
		}
		defer clear(key)
		if err := approvalconfig.StartLocal(ctx, store, key); err != nil {
			return err
		}
		fmt.Fprintln(out, "Local approval helper paired")
		return nil
	case "pair":
		if *address == "" || flags.NArg() != 0 || *helperState != "" {
			return errors.New("usage: aact approval pair --address HTTP(S)://IP:PORT [--label NAME]")
		}
		key, err := store.Key()
		if err != nil {
			return err
		}
		defer clear(key)
		peer, err := approvalconfig.Pair(ctx, key, *address, approvalconfig.Label(), terminalPairConfirmation(in, errOut))
		if err != nil {
			return err
		}
		existing, err := store.List()
		if err != nil {
			return err
		}
		for _, other := range existing {
			if other.URL == peer.URL && other.ID() != peer.ID() {
				return errors.New("approval address already belongs to a different helper; remove its old pairing first")
			}
		}
		if *label != "" {
			peer.Label = *label
		}
		if err := store.Save(peer); err != nil {
			return err
		}
		fmt.Fprintf(out, "Paired %s (%s)\n", peer.Label, peer.ID())
		return nil
	case "status":
		if flags.NArg() != 0 {
			return errors.New("usage: aact approval status [--helper-state DIRECTORY]")
		}
		peers, err := store.List()
		if err != nil {
			return err
		}
		if len(peers) == 0 {
			fmt.Fprintln(out, "No approval peers configured")
			return nil
		}
		key, err := store.Key()
		if err != nil {
			return err
		}
		defer clear(key)
		for _, peer := range peers {
			status := "paired"
			if peer.URL != "" {
				probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				err := approval.Probe(probeCtx, key, approval.Target{URL: peer.URL, Key: peer.Key, Label: peer.Label})
				cancel()
				switch {
				case approval.IsIdentityMismatch(err):
					status = "identity mismatch"
				case err != nil:
					status = "unreachable"
				default:
					status = "reachable"
				}
			}
			fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", peer.Label, peer.ID(), peer.URL, status)
		}
		return nil
	case "address":
		if flags.NArg() != 1 || *address == "" {
			return errors.New("usage: aact approval address --address HTTP(S)://IP:PORT FINGERPRINT")
		}
		peers, err := store.List()
		if err != nil {
			return err
		}
		for _, peer := range peers {
			if peer.ID() == flags.Arg(0) && peer.URL != "" {
				peer.URL = strings.TrimSuffix(*address, "/")
				peer.Local = false // Explicit user address takes precedence over local detection.
				return store.Save(peer)
			}
		}
		return errors.New("approval helper fingerprint not found")
	case "unpair":
		if flags.NArg() != 1 {
			return errors.New("usage: aact approval unpair [--helper-state DIRECTORY] FINGERPRINT")
		}
		return store.Remove(flags.Arg(0))
	default:
		return errors.New("usage: aact approval helper|pair|local|status|address|unpair")
	}
}

func terminalPairConfirmation(in io.Reader, out io.Writer) approvalconfig.ConfirmPairing {
	return func(ctx context.Context, label, code string) bool {
		fmt.Fprintf(out, "Pair with %q? Compare code %s on both machines. Type yes if they match: ", label, code)
		result := make(chan bool, 1)
		go func() {
			answer, err := bufio.NewReader(io.LimitReader(in, 256)).ReadString('\n')
			result <- (err == nil || errors.Is(err, io.EOF)) && strings.EqualFold(strings.TrimSpace(answer), "yes")
		}()
		select {
		case <-ctx.Done():
			return false
		case ok := <-result:
			return ok
		}
	}
}
