package vault

import (
	"fmt"
	"net"
	"os"
)

const daemonAPIPortName = "daemon-api-port"

// Reusing the published port lets already-running containers retain their
// pinned daemon handoff even if the daemon loses its pending requests.
func listenDaemonAPI(store *Store, address string) (net.Listener, error) {
	host, requestedPort, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	previous, _, err := store.Get(daemonSecretNamespace, daemonAPIPortName)
	if err != nil {
		return nil, err
	}
	if requestedPort == "0" && validPort(string(previous)) {
		listener, err := net.Listen("tcp", net.JoinHostPort(host, string(previous)))
		if err == nil {
			return listener, nil
		}
		fmt.Fprintln(os.Stderr, "could not reuse the previous daemon API port; existing MCPs may need to restart")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	port := portOf(listener.Addr())
	if port != string(previous) {
		if err := store.Put(daemonSecretNamespace, daemonAPIPortName, []byte(port)); err != nil {
			_ = listener.Close()
			return nil, fmt.Errorf("save AACT daemon API port: %w", err)
		}
	}
	return listener, nil
}
