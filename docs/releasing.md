# Releasing AACT

Release a reviewed change by adding exactly one of `release:patch`,
`release:minor`, or `release:major` to its pull request before merging it into
`main`. A merged pull request without a release label does not request a release.
Conflicting or unknown `release:` labels fail the request. The label authorizes
the workflow to update the README version on `main` and publish that release.

The labeled merge starts **Release labeled pull request**, which requests and
monitors **Build and publish release artifacts**. Release requests are queued;
each new release uses the latest `main` when publication starts. The workflow
calculates the version from existing tags and records the requesting PR in the
README version commit. Replaying a completed request does not create another
release. If `main` advances while its version commit is being pushed, the push
fails; retry from the latest `main`.

Publication tests the source, validates the archives, and builds and publishes
multi-platform MCP images before GoReleaser uploads the release assets. The
version tag used for builds is local to the runners. GoReleaser publishes the
GitHub release and creates its remote tag only after the release assets have
been uploaded. Confirm the workflow succeeded and verify the release assets and
image tags before reporting the release complete.

The README points at the new version from the time its commit is pushed, before
publication finishes. Versioned container images can also appear before the
GitHub release is published. If publication fails before the remote tag exists,
rerun the failed **Build and publish release artifacts** run for the same PR;
it reuses that PR's prepared version and exact source commit so partially
published images cannot change. A new release
request is rejected while a different prepared version is unpublished. If a
monitoring request is canceled or cannot confirm dispatch, inspect GitHub
Actions before retrying: publication may still be running.

For an existing tag whose publication failed, rerun **Build and publish release
artifacts** from `main` with `release_tag` set to that existing tag. Leave
`publish_assets_only` off to retry image and release publication. If the required
public multi-platform images already exist and only GitHub release assets need
publishing, set `publish_assets_only` to `true`; that path verifies the existing
images before publishing the assets. Do not create a replacement tag.
