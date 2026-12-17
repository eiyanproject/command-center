# Sourced by run.sh. Dependabot must cover every dependency ecosystem in the repo.
test_dependabot_covers_ecosystems() {
  f="$REPO/.github/dependabot.yml"
  expect [ -f "$f" ]
  if [[ -f "$REPO/go.mod" ]]; then has "$f" "package-ecosystem: gomod"; fi
  if [[ -d "$REPO/.github/workflows" ]]; then has "$f" "package-ecosystem: github-actions"; fi
  if [[ -f "$REPO/package.json" ]]; then has "$f" "package-ecosystem: npm"; fi
  if compgen -G "$REPO/Dockerfile*" >/dev/null; then has "$f" "package-ecosystem: docker"; fi
}
t dependabot_covers_ecosystems test_dependabot_covers_ecosystems
