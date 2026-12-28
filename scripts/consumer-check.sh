#!/bin/sh
# Uses MailVault the way somebody outside this repository does: a new module
# in an empty directory that gets the Go client with `go get`, compiles the
# example program of docs/api.md against it, and installs both executables
# with `go install`. No replace directive, no go.work, no path into this
# checkout and no credentials: a module cache of its own, and the module
# fetched from a module proxy like any other.
#
#   scripts/consumer-check.sh candidate
#       The tree this is run from: what is committed plus changes to tracked
#       files. It is packed as the proxy would serve it and offered from a
#       proxy made of files, so the check needs no network, and a commit
#       does not have to be published anywhere to be checked. Dependencies
#       come from the module cache already on this machine.
#
#   scripts/consumer-check.sh published <version>
#       What proxy.golang.org serves for <version>: a tag (v0.2.0), a branch
#       (main), a commit, or "latest". Checksums are verified against
#       sum.golang.org. This is the check of a release after it is tagged,
#       and of the install commands the documents give.
set -eu

usage() {
	echo "usage: $0 candidate | published <version>" >&2
	exit 2
}

mode="${1:-}"
case "$mode" in
candidate) [ $# -eq 1 ] || usage ;;
published) [ $# -eq 2 ] || usage ;;
*) usage ;;
esac

root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
module="$(sed -n 's/^module //p' "$root/go.mod")"
host_cache="$(go env GOMODCACHE)"

work="$(mktemp -d)"
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

# Nothing of this machine's Go configuration decides where a module comes
# from: a GOPRIVATE that names the module would send the go command to the
# repository itself, with whatever credentials git has.
export GOWORK=off GOFLAGS=-mod=mod GOPRIVATE= GONOPROXY= GONOSUMDB= GOINSECURE=
export GOMODCACHE="$work/modcache" GOBIN="$work/bin"
export GIT_TERMINAL_PROMPT=0

if [ "$mode" = candidate ]; then
	# Tracked files as they are now, uncommitted changes included. `git
	# stash create` makes the commit without touching the tree or the
	# stash; with nothing changed it prints nothing, and HEAD is the tree.
	tree="$(git -C "$root" -c user.name=consumer-check -c user.email=consumer-check@localhost stash create)"
	[ -n "$tree" ] || tree=HEAD
	version=v0.0.0-candidate

	served="$work/proxy/$module/@v"
	mkdir -p "$served"
	echo "$version" >"$served/list"
	printf '{"Version":"%s","Time":"%s"}\n' "$version" \
		"$(TZ=UTC git -C "$root" log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD)" >"$served/$version.info"
	git -C "$root" show "$tree:go.mod" >"$served/$version.mod"
	git -C "$root" archive --format=zip --prefix="$module@$version/" -o "$served/$version.zip" "$tree"

	# The dependencies are not what is being checked. They are read from
	# this machine's module cache, verified against go.sum when they were
	# fetched, and this fetches only the ones it does not have yet.
	(cd "$root" && GOMODCACHE="$host_cache" go mod download)
	export GOPROXY="file://$work/proxy,file://$host_cache/cache/download" GOSUMDB=off
else
	version="$2"
	# The proxy alone, never the repository: no git, so no credentials.
	export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
fi

echo "== $module@$version, as a consumer gets it ($mode)"

# The program a reader of docs/api.md copies: its first Go block that is a
# whole program.
mkdir "$work/consumer"
cd "$work/consumer"
awk '
	/^```go$/ { inblock = 1; block = ""; next }
	/^```$/ && inblock { inblock = 0; if (block ~ /package main/ && !done) { printf "%s", block; done = 1 }; next }
	inblock { block = block $0 "\n" }
' "$root/docs/api.md" >main.go
[ -s main.go ] || { echo "no example program found in docs/api.md" >&2; exit 1; }

go mod init example.com/consumer >/dev/null 2>&1
echo "-- go get $module/pkg/mailvault@$version"
go get "$module/pkg/mailvault@$version"
go build -o "$work/consumer/example" .
if grep -q '^replace' go.mod; then
	echo "the consumer's go.mod has a replace directive" >&2
	exit 1
fi
case "$(go list -m -f '{{.Dir}}' "$module")" in
"$GOMODCACHE"/*) ;;
*) echo "the module was not built from the consumer's own module cache" >&2; exit 1 ;;
esac
echo "the example of docs/api.md compiles against $(go list -m "$module")"
echo "modules in its build, besides the standard library:"
go list -deps -f '{{with .Module}}{{.Path}} {{.Version}}{{end}}' . | sort -u | sed 's/^/   /'

if [ "$mode" = candidate ]; then
	# Only the checkout has this API until the next candidate ships.
	cat > version.go <<'EOF'
package main
import (
	"fmt"
	"github.com/mailvault/mailvault/pkg/mailvault"
)
func main() { fmt.Print(mailvault.SDKVersion()) }
EOF
	actual="$(go run version.go)"
	[ "$actual" = "$version" ] || { echo "SDK reported $actual, expected $version" >&2; exit 1; }
fi

for cmd in mailvault mailvaultd; do
	echo "-- go install $module/cmd/$cmd@$version"
	go install "$module/cmd/$cmd@$version"
done
"$GOBIN/mailvault" version
"$GOBIN/mailvaultd" --version
echo "== ok"
