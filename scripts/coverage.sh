#!/usr/bin/env bash
# Coverage gate (spec п. 10.4: not below 60 %): prints the total statement
# coverage of a Go cover profile and the weakest packages, and fails when
# the total is below the threshold.
#
#   scripts/coverage.sh coverage.out        # threshold 60
#   scripts/coverage.sh coverage.out 75
#
# The total is weighted by statements, as `go tool cover -func` counts it.
# A block listed twice (the same file in several test binaries) counts once,
# covered if any run covered it. Packages matching EXCLUDE (an awk regex,
# default: the test helpers storagetest and pgtest — test code that has no
# tests of its own) are left out. Needs only awk.
set -euo pipefail

profile=${1:?usage: scripts/coverage.sh PROFILE [THRESHOLD]}
threshold=${2:-60}
weakest=5
exclude=${EXCLUDE-/(storagetest|pgtest)$} # EXCLUDE= (empty) counts everything

[ -s "$profile" ] || {
	echo "coverage: profile $profile is missing or empty" >&2
	exit 2
}

awk -v threshold="$threshold" -v weakest="$weakest" -v exclude="$exclude" '
	NR == 1 && /^mode:/ { next }
	NF != 3 { next }
	{
		# github.com/x/y/pkg/file.go:12.2,14.3 2 1
		block = $1
		if (!(block in stmts)) {
			stmts[block] = $2
			file = block
			sub(/:[^:]*$/, "", file)
			pkg[block] = file
			sub(/\/[^\/]*$/, "", pkg[block])
			if (exclude != "" && pkg[block] ~ exclude) skip[block] = 1
		}
		if ($3 > 0) covered[block] = 1
	}
	END {
		for (b in stmts) {
			if (b in skip) {
				if (!(pkg[b] in excluded)) excluded[pkg[b]] = 0
				excluded[pkg[b]] += stmts[b]
				continue
			}
			p = pkg[b]
			total += stmts[b]
			ptotal[p] += stmts[b]
			if (b in covered) {
				hit += stmts[b]
				phit[p] += stmts[b]
			}
		}
		if (total == 0) {
			print "coverage: no statements in the profile" > "/dev/stderr"
			exit 2
		}
		n = 0
		for (p in ptotal) {
			n++
			name[n] = p
			pct[n] = 100 * phit[p] / ptotal[p]
		}
		# Selection sort by coverage, lowest first: a few dozen packages.
		for (i = 1; i <= n; i++)
			for (j = i + 1; j <= n; j++)
				if (pct[j] < pct[i]) {
					t = pct[i]; pct[i] = pct[j]; pct[j] = t
					t = name[i]; name[i] = name[j]; name[j] = t
				}
		printf "weakest packages:\n"
		for (i = 1; i <= n && i <= weakest; i++)
			printf "  %5.1f%%  %s\n", pct[i], name[i]
		for (p in excluded)
			printf "excluded (EXCLUDE): %s, %d statements\n", p, excluded[p]
		got = 100 * hit / total
		printf "total coverage: %.1f%% (threshold %s%%)\n", got, threshold
		if (got < threshold) {
			printf "coverage: %.1f%% is below %s%%\n", got, threshold > "/dev/stderr"
			exit 1
		}
	}
' "$profile"
