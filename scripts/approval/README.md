# Native approval prompts

## macOS

Run `scripts/approval/build-macos-prompt.sh /path/to/bin/aact-approval-prompt` on
macOS with Apple's Command Line Tools installed. The script builds a universal
executable for arm64 and x86_64. Place it beside the AACT executable that hosts
the approval helper. Users receive the compiled executable in the release.
LocalAuthentication chooses the verification method from the methods enabled
for the account. The helper needs access to a logged-in user's desktop session.

## Windows

The AACT executable contains the Windows prompt worker. Run the approval helper
in the Windows user's interactive desktop session. The worker asks Credential
UI for a credential and uses Windows Local Security Authority to obtain a logon
token. Approval requires the token's SID to match the worker account. The
worker clears the native credential buffer before freeing it after validation.
Request retraction terminates the worker process and relies on Windows to
reclaim the process memory. Windows Hello-only accounts may not have a
credential provider compatible with this verification route.

## Linux desktops

Linux requires polkit, its desktop authentication agent, and
`/usr/bin/pkcheck` and `/usr/bin/pkaction`. Ask the system administrator to
replace `@AACT_USER@` in `org.aact.approval.policy.in` with the local desktop
account that runs the helper. Install the resulting file as
`/usr/share/polkit-1/actions/org.aact.approval.policy`, owned by root with mode
0644. The owner annotation allows that user to supply operation text for this
action. Keep the action on `auth_self` without caching, and leave the action
out of rules that override its authentication method or grant it implicitly.

Start the approval helper within the named account's active local desktop
session. Without the matching policy and desktop agent, verification is
unavailable. WSL uses the Windows helper independently of this desktop policy.
