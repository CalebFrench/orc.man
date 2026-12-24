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

  # check: the bar a change has to clear - build, vet, formatted, tests. The steps live in
  # scripts/check, because the server image's build stage runs that same file and the two
  # bars must not be able to drift apart; what is left here is the devenv bit of it.
  #
  # scripts/check runs the tests under -race, which is the local bar's own and stricter
  # than the merge gate's on purpose: the gate in config.yaml runs plain `go test ./...`,
  # because the image it runs in carries no cgo toolchain for the race runtime. So a green
  # merge does not mean -race was run, and anyone chasing a missing -race in the gate, or a
  # devenv shell it should have had, is chasing something that was never there.
  scripts.check.exec = ''
    cd "$DEVENV_ROOT"
    exec ./scripts/check
  '';

  enterTest = ''
    out=$(mktemp -d)
    go build -o "$out/" ./... && go vet ./... && test -z "$(gofmt -l .)"
    rm -rf "$out"
  '';
}
