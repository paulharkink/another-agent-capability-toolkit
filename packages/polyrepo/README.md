# Polyrepo

Polyrepo connects real OpenCode conversations across repositories and machines.
Each machine runs one shared Polyrepo instance. Configure one target per remote
OpenCode service; `local` is reserved for the machine running the gateway.

Before starting Polyrepo, configure the local git-repo-map capability, scan and
save its map. Polyrepo reads that saved skill through a read-only skill reader;
starting it does not scan repositories. Configure the Polyrepo instance's MCP
port and the address of the local OpenCode service as seen from the container.
Choose a distinct MCP registration name and local port for each gateway when
machines share a Docker engine, as WSL and Windows can with Docker Desktop.
Keep **Allow other AACT installations to use this instance** disabled for each
gateway so each installation uses its own local OpenCode configuration.
For each remote target, configure its OpenCode service address and, when needed,
its password. The local service password is an instance setting when needed.
Passwords are stored in AACT Vault and provided to the gateway through AACT's
entry-scoped handoff.

Refresh each remote map explicitly through the Polyrepo MCP tool. The combined
map includes the local map and cached remote maps. If a target's address changes,
refresh its map before using it again. Notes and hidden entries are managed in
the producing machine's git-repo-map configuration.

The gateway opens an OpenCode event stream before sending a message, waits for
the submitted turn's parent execution to finish, and leaves permission
requests for the user to handle in the destination conversation. It sends a
permission notice to the originating OpenCode TUI when that session is reachable
through the configured local service. OpenCode 2.5.1's ACP client does not show
that notice while the tool call is waiting; ACP can use a separate private
server whose session is not reachable through the configured service. In that
case the call remains open and the notice cannot be delivered to the originating
session. Handle any required permission in the destination conversation.

Release archives include Linux amd64 and arm64 gateway binaries in the Docker
build context. For a local image build from a source checkout, first run
`scripts/build-polyrepo-binaries.sh packages/polyrepo/container/bin` from the
repository root and copy `LICENSE` and `THIRD_PARTY_NOTICES.md` into
`packages/polyrepo/container`. The packaged release context needs no host Go
installation or manual staging.
