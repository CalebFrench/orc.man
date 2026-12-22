{ pkgs, ... }:
{
  languages.go.enable = true;

  packages = [
    pkgs.curl # health checks
    pkgs.git
  ];

  # run: start the server in the foreground. :8090 unless ORCMAN_LISTEN says otherwise.
  scripts.run.exec = ''
    cd "$DEVENV_ROOT"
    go run .
  '';

  # check: the bar a change has to clear - build, vet, formatted, tests. The build
  # writes into a scratch dir: `go build ./...` puts a binary named after the module
  # in the working directory, which dirties a tree that may be mounted read-only.
  # Tests run under -race: the store guards each conversation with a lock, and a lost
  # update to a Go map is a crash rather than a wrong answer, so a data race here is
  # not something a test run can be lucky about.
  scripts.check.exec = ''
    cd "$DEVENV_ROOT"
    out=$(mktemp -d)
    trap 'rm -rf "$out"' EXIT
    go build -o "$out/" ./...
    go vet ./...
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
