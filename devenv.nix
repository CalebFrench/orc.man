{ pkgs, ... }:
{
  languages.go.enable = true;

  packages = [
    pkgs.curl # health checks
    pkgs.git
  ];

  # run: start the server in the foreground, with no config file present: it uses
  # the built-in defaults, so 127.0.0.1:8090 and ./data, unless -config, -listen,
  # ORCMAN_CONFIG or ORCMAN_LISTEN says otherwise.
  scripts.run.exec = ''
    cd "$DEVENV_ROOT"
    go run .
  '';

  # check: the bar a change has to clear - build, vet, formatted, tests. The build
  # writes into a scratch dir: `go build ./...` puts a binary named after the module
  # in the working directory, which dirties a tree that may be mounted read-only.
  #
  # The vet under -tags routercheck covers internal/model/router_check_test.go, the
  # real-router check that no plain build compiles: it is a test file nobody builds
  # on the way to anything else, and a rot in it would be found by whoever first
  # tries to check a live router, which is the worst moment to find it.
  # Tests run under -race: the store guards each conversation with a lock, and a lost
  # update to a Go map is a crash rather than a wrong answer, so a data race here is
  # not something a test run can be lucky about.
  #
  # This -race is the local bar's own, and stricter than the merge gate's on purpose: the
  # gate in config.yaml runs plain `go test ./...`, because the image it runs in carries no
  # cgo toolchain for the race runtime. So a green merge does not mean -race was run, and
  # anyone chasing a missing -race in the gate, or a devenv shell it should have had, is
  # chasing something that was never there.
  scripts.check.exec = ''
    cd "$DEVENV_ROOT"
    out=$(mktemp -d)
    trap 'rm -rf "$out"' EXIT
    go build -o "$out/" ./...
    go vet ./...
    go vet -tags routercheck ./...
    unformatted=$(gofmt -l .)
    if [ -n "$unformatted" ]; then
      echo "not gofmt'd:" >&2
      echo "$unformatted" >&2
      exit 1
    fi
    go test -race ./...
  '';

  enterTest = ''
    out=$(mktemp -d)
    go build -o "$out/" ./... && go vet ./... && test -z "$(gofmt -l .)"
    rm -rf "$out"
  '';
}
