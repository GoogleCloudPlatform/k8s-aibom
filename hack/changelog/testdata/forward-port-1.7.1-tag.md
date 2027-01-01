# Changelog

All notable changes to k8s-aibom are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
[Semantic Versioning](https://semver.org/) (see `VERSIONING.md`).

## [Unreleased]

## [1.7.1] - 2026-12-14 (security PATCH)

### Security

- **Built with Go 1.26.12 and `golang.org/x/net` v0.64.0.** Go 1.26.12
  fixes several `net/http` and `mime/multipart` issues (GO-2026-7052,
  GO-2026-7051, GO-2026-7049, GO-2026-7039, GO-2026-7037), and
  `govulncheck` reported call paths to them from the webhook and GCS
  sinks and from `kubectl aibom`. They are resource-exhaustion and
  proxy connection-reuse issues in HTTP handling; the controller makes
  outbound requests only to the API server, to sinks the operator
  configures and to Sigstore services when verification is enabled.
  The root and `verifier` modules move to the `go 1.26.12` directive;
  `golang.org/x/crypto`, `x/sys`, `x/text`, `x/term`, `x/sync` and
  `x/mod` move with `x/net`. `govulncheck` is clean on both modules.
  No change to the controller's behaviour, the CRDs, the chart values,
  the ClusterRole or the emitted document: upgrading from 1.7.0 is an
  image and chart version bump only.

### Fixed

- **Release workflow: chart pushes retry and fail closed** (#423). A
  registry error during a chart push no longer passes silently; the
  push is retried and the release stops if it does not succeed. This
  is the fix made on `main` after the v1.7.0 publication needed a
  second attempt. It changes how the release is produced, not what is
  in it.

## [1.7.0] - 2026-11-24

### Added

- older release
