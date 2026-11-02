#!/usr/bin/env bash
# Fails when a service is built from a folder that its path filter in
# .github/workflows/deploy.yml doesn't cover: its own module, a package of a
# sibling module it imports (shared/, db/), or that module's go.mod/go.sum.
# Without this, a change there merges green and never deploys (the deploy job
# is skipped).
#
# Usage (from the repository root): bash scripts/check-deploy-filters.sh
set -euo pipefail

workflow=.github/workflows/deploy.yml

# The patterns listed under one dorny/paths-filter key in deploy.yml (the key
# alone on its line; `key: ${{ ... }}` job outputs don't count).
filter_patterns() {
	awk -v key="$1:" '
		$1 == key && NF == 1 { inside = 1; next }
		inside && /^ *- / { gsub(/^ *- *'\''?|'\''? *$/, ""); print; next }
		inside { exit }
	' "$workflow"
}

module_path=github.com/renderops-ai/renderops-sandbox/

# The repository paths a module's commands are built from: each of the
# module's own packages (worker/internal/session, ...) and its go.mod/go.sum,
# each package of a sibling module they import (shared/plane, db/platform, ...)
# and each such sibling's go.mod/go.sum. Built as the deploy builds them: from
# the module's own go.mod, not the workspace.
build_inputs() {
	local module=$1 packages
	shift
	packages=$(cd "$module" && GOWORK=off go list -deps "$@") || return 1
	sed -n "s#^$module_path##p" <<<"$packages" | awk -F/ -v own="$module" '
		$1 == own { print; next }
		{ print $1 "/" $2; siblings[$1] = 1 }
		END {
			print own "/go.mod"; print own "/go.sum"
			for (m in siblings) { print m "/go.mod"; print m "/go.sum" }
		}
	' | sort -u
}

# check <filter key> <module> <command package>...
check() {
	local key=$1
	shift
	local patterns inputs missing=0
	patterns=$(filter_patterns "$key")
	if [ -z "$patterns" ]; then
		echo "deploy.yml has no '$key' filter" >&2
		return 1
	fi
	# A failed go list must fail the check, not leave it nothing to check.
	if ! inputs=$(build_inputs "$@"); then
		echo "could not list the packages of $*" >&2
		return 1
	fi
	while read -r pkg; do
		local covered=0
		while read -r pattern; do
			local prefix=${pattern%/\*\*}
			if [ "$pkg" = "$prefix" ] || [[ "$pkg" == "$prefix"/* ]]; then
				covered=1
				break
			fi
		done <<<"$patterns"
		if [ "$covered" = 0 ]; then
			echo "deploy filter '$key' misses $pkg (a build input of $*)" >&2
			missing=1
		fi
	done <<<"$inputs"
	return "$missing"
}

status=0
check control_plane control-plane ./cmd/control-plane ./cmd/preview-gateway || status=1
check orchestrator orchestrator ./cmd/orchestrator || status=1
check worker worker ./cmd/worker || status=1
if [ "$status" = 0 ]; then
	echo "deploy filters cover every folder each service is built from"
fi
exit "$status"
