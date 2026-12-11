---
name: polyrepo
description: Use when locating a repository across configured machines or coordinating work in another repository's real OpenCode session.
---

# Polyrepo

Use the Polyrepo `polyrepo_map` tool to find repositories across this machine and configured remote machines. It includes the local git-repo-map and each explicitly refreshed remote map. Prefer it when choosing where to work; the local git-repo-map contains only this machine's repositories. Read the notes before selecting a machine or checkout.

Use the configured machine and checkout from that map. When work belongs in another repository, list its real OpenCode sessions and ask the user whether to continue an existing session or create a new one. Create a root session in that repository when requested. Send messages to that session and read its responses through Polyrepo; do not treat it as a subagent or work directly in a foreign repository.

Refresh a remote machine's map explicitly when requested. Hidden local repositories are omitted from its published map. Permission requests must be handled in the destination conversation. OpenCode's ACP integration may not display a permission notice while a Polyrepo call is waiting; use the destination OpenCode conversation to handle it.
