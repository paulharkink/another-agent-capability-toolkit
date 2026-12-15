# Releasing AACT

Use the repository's automated release workflow. Do not create or push version
tags manually or open a release PR.

1. Finish and review the feature PRs that belong in the release and merge them
   to `main` with the maintainer's explicit approval.
2. Run **Request release** on `main` and choose a patch, minor, or major bump.
   A release request explicitly authorizes this workflow to commit its README
   version update directly to `main`, create the matching tag, and start
   publication. The workflow verifies both README install commands, commits the
   update, and atomically pushes the commit and tag. If `main` advances or the
   tag already exists, neither ref is pushed; start a fresh request after
   checking the remote state. The request remains running until publication
   finishes and reports failure if publication fails or cannot be monitored.
   Another request is held while this one is running; if it fails or is
   canceled, a queued request can start immediately.
3. Check **Build and publish release artifacts**. It runs the
   Go tests and GoReleaser validation, builds and publishes the multi-platform
   MCP images, assembles their manifests, and publishes the GitHub release
   assets. Confirm the workflow succeeded and verify the release assets and
   image tags before reporting the release complete. If monitoring is canceled
   or fails, inspect the publication run: it may still be running even though
   the request has ended. Recover any failed publication before requesting
   another release.

The README points at the new version from the time the commit is pushed, before
publication finishes. The tag must point to `main` after the feature PRs have
been merged. If dispatch or monitoring fails after the tag was pushed, inspect
GitHub Actions first: publication may still be running. When no publication
run is active and publication did not start or has failed, rerun **Build and
publish release artifacts** from `main` with `release_tag` set to the existing
tag (for example, `v0.8.3`). Leave `publish_assets_only` off to retry image and
release publication. If the required public multi-platform
images already exist and only GitHub release assets need publishing, set
`publish_assets_only` to `true`; that path verifies the existing images before
publishing the assets. Do not create a replacement tag.
