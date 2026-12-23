# Changelog fragments

Each pull request with a user-visible change adds one file in this directory
instead of editing `CHANGELOG.md`.

- **Filename:** `<PR number>-<short-slug>.md` (lowercase letters, digits, and
  hyphens, for example `440-changelog-fragments.md`).
- **First line:** one of `Added`, `Changed`, `Deprecated`, `Removed`,
  `Fixed`, `Security`, or `API contract`.
- **Body:** the changelog entry exactly as it should appear in `CHANGELOG.md`.
  It cannot contain `#`, `##` or `###` headings, or an unclosed code fence.
  Headings inside a fenced code block are fine.

Example:

```markdown
Fixed

- **Example fix** (#440). Describe the user-visible change.
```

Run `make changelog-preview` to view the assembled `[Unreleased]` section,
and `make verify-changelog` to validate fragments. At release time, the
release owner runs `make changelog-release VERSION=x.y.z`. If that command
fails while removing fragments, fix the cause and run it again with the same
version.
