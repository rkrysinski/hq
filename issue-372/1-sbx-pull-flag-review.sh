#!/bin/sh
# 1-sbx-pull-flag-review.sh SBX: the two calls that create a sandbox, with
# --pull as hq now gives it, handed to the binary's parser with --help;
# "accepted" when the parser knows every flag (as in issue-172's review).
bin=$1
export HOME=$(mktemp -d)
check() {
    out=$("$bin" "$@" --help 2>&1 </dev/null)
    if printf '%s' "$out" | grep -qi 'unknown flag\|unknown shorthand\|unknown command'; then
        printf '%-120s %s\n' "sbx $*" "REJECTED: $(printf '%s' "$out" | grep -i 'unknown' | head -1)"
    else
        printf '%-120s %s\n' "sbx $*" "accepted"
    fi
}
"$bin" version 2>&1 | head -1
check create --no-progress --name hq-local-app --template ghcr.io/o/i:latest --pull always --static-mcp a,b claude /w/app
check run --detach --name hq-local-app --template ghcr.io/o/i:latest --pull always --static-mcp a,b --model m --provider p claude /w/app
printf '%s\n' "-- the help of --pull:"
"$bin" create --help 2>&1 | grep -- '--pull' | sed 's/^ */create: /'
"$bin" run --help 2>&1 | grep -- '--pull' | sed 's/^ */run:    /'
printf '%s\n' "-- a flag the parser does not know, as a control:"
check create --no-progress --pulll always claude /w/app
