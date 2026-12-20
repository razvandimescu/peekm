# Release Process

This document describes how to create a new release of peekm.

## Prerequisites

1. **GitHub repository**: Ensure you have push access to the repository
2. **Homebrew tap repository**: Create `homebrew-tap` repository at https://github.com/razvandimescu/homebrew-tap
3. **npm account**: Create account at https://www.npmjs.com and generate access token
4. **GitHub secrets**: Add the following secrets to your repository:
   - `HOMEBREW_TAP_GITHUB_TOKEN`: Personal access token with repo write access
   - `NPM_TOKEN`: npm access token for publishing

## Release Steps

### 1. Prepare the Release

Ensure all changes are committed and pushed to main branch:

```bash
git status
git log --oneline -5
```

### 2. Create a Git Tag

Create and push a version tag:

```bash
# For a new version (e.g., 0.1.0)
git tag -a v0.1.0 -m "Release v0.1.0"
git push origin v0.1.0
```

### 3. Automated Release Process

When you push the tag, the Release workflow (`.github/workflows/release.yml`) does these steps:

1. It runs the quality checks (`make check`).
2. It builds the binaries for all platforms with goreleaser.
3. It creates the GitHub Release with the archives and `checksums.txt`.
4. It updates the Homebrew tap.
5. It renders the release fractal and the changelog.
6. It publishes the npm packages.
7. It redeploys peekm.dev, so that `latest.json` names the new release.

### 4. Retry a Failed npm Publish

Open the Release run in GitHub Actions and click "Re-run failed jobs".

If the run is too old to re-run, publish from your machine:

1. Download the release archives with `gh release download "v$VERSION" -D dist`.
2. Extract each archive into `dist/peekm_<os>_<arch>/`, as the `publish-npm` job in `release.yml` does.
3. Run `./scripts/publish-npm.sh $VERSION`.

### 5. Verify the Release

**GitHub Releases**:
```bash
# Visit: https://github.com/razvandimescu/peekm/releases
# Verify binaries are present and checksums are correct
```

**Homebrew**:
```bash
brew tap razvandimescu/tap
brew install peekm
peekm --version
```

**npm**:
```bash
npm install -g @peekm/peekm
peekm --version
```

## Version Numbering

We follow [Semantic Versioning](https://semver.org/):

- **MAJOR** version (v1.0.0 > v2.0.0): Breaking changes
- **MINOR** version (v0.1.0 > v0.2.0): New features, backwards compatible
- **PATCH** version (v0.1.0 > v0.1.1): Bug fixes, backwards compatible

## Rollback

If a release has issues:

1. **Delete the tag**:
   ```bash
   git tag -d v0.1.0
   git push origin :refs/tags/v0.1.0
   ```

2. **Delete the GitHub release** (via web UI)

3. **Unpublish from npm** (within 72 hours):
   ```bash
   npm unpublish @peekm/peekm@0.1.0
   # Also unpublish platform packages
   npm unpublish @peekm/darwin-arm64@0.1.0
   # ... etc
   ```

4. **Homebrew** will auto-update on next release

## Post-Release

After a successful release:

1. Update README if needed (remove "Coming soon" labels)
2. Announce on relevant channels
3. Monitor GitHub issues for bug reports

## Testing Pre-releases

To test the release process without publishing:

```bash
# Create an alpha/beta tag
git tag -a v0.1.0-alpha.1 -m "Alpha release"
git push origin v0.1.0-alpha.1

# goreleaser will mark it as pre-release automatically
```

## Troubleshooting

**goreleaser fails**:
- Check `.goreleaser.yml` syntax
- Ensure Go tests pass: `go test ./...`
- Check goreleaser locally: `goreleaser release --snapshot --clean`

**Homebrew tap fails**:
- Verify `HOMEBREW_TAP_GITHUB_TOKEN` secret is set
- Ensure `homebrew-tap` repository exists
- Check token has write permissions

**npm publish fails**:
- Verify `NPM_TOKEN` secret is set
- Ensure package name is available (first release only)
- Check npm package naming: `@peekm/*` scope
