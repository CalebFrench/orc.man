#!/bin/sh
# check.sh — the real-router check of ticket model-wiring-and-budget-c97e3b18.
#
# `go test ./...` never reaches a network: every model test in this repository runs
# against a fake upstream inside the same process, and it passes with a router
# nowhere in sight. Two things a fake cannot vouch for are checked here instead,
# against a router that is actually running:
#
#   - that the router accepts a chat completion declaring `tools`
#   - that a model asked to choose between two things calls ask_user
#
# and with them the facts only a live router supplies: meta.n_ctx on a model entry,
# the session it reports back as pinned by prompt_cache_key, and usage.prompt_tokens.
#
# The check lives in internal/model/router_check_test.go behind the `routercheck`
# build tag, so it is compiled and run only from here.
#
# Usage:
#
#   ORCMAN_CHECK_BASE_URL=http://router.example:8080/v1 ./check.sh
#
# Environment:
#
#   ORCMAN_CHECK_BASE_URL  required: the router's OpenAI-compatible root, path
#                          included, exactly as router.base_url takes it.
#   ORCMAN_CHECK_KEY       the router's API key. When it is unset and
#                          ORCMAN_CHECK_AUTH_FILE names a readable JSON file, the
#                          key is taken from the "key" of that file's "llama.cpp"
#                          object, which is how the local harness keeps it. Neither
#                          the key nor the location of that file is written into
#                          this repository, and nothing here prints the key.
#   ORCMAN_CHECK_AUTH_FILE where to look for the key when ORCMAN_CHECK_KEY is unset.
#   ORCMAN_CHECK_MODEL     which model to ask. Defaults to model.default of the
#                          application's own defaults, so leaving it out checks the
#                          deployment you would actually start.
#   ORCMAN_CHECK_TIMEOUT   how long one call may take, as a Go duration (90s, 5m).
#   ORCMAN_CHECK_OVERFLOW  set to anything to also send a prompt deliberately longer
#                          than the model's context. That costs a full context's
#                          worth of tokens and is slow, which is why it is opt-in; it
#                          confirms that the sentence your router uses to refuse an
#                          over-long prompt is one this application recognises as a
#                          context overflow rather than a plain failure.
#
# Anything else given on the command line is passed through to go test, so
# `./check.sh -run Tools` works the way you would expect.

set -eu

if [ -z "${ORCMAN_CHECK_BASE_URL:-}" ]; then
	cat >&2 <<-EOF
	check.sh: ORCMAN_CHECK_BASE_URL has to name the router to check, as in
	  ORCMAN_CHECK_BASE_URL=http://router.example:8080/v1 ./check.sh
	That address is deliberately not written into this repository: it is the
	deployment's, and a copy of it in the source is a fact nobody can change.
	EOF
	exit 2
fi

if [ -z "${ORCMAN_CHECK_KEY:-}" ] && [ -n "${ORCMAN_CHECK_AUTH_FILE:-}" ]; then
	if [ ! -r "$ORCMAN_CHECK_AUTH_FILE" ]; then
		echo "check.sh: ORCMAN_CHECK_AUTH_FILE=$ORCMAN_CHECK_AUTH_FILE cannot be read" >&2
		exit 2
	fi
	key=$(sed -n '/"llama.cpp"/,/}/ { s/.*"key"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p; }' "$ORCMAN_CHECK_AUTH_FILE" | head -n 1)
	if [ -z "$key" ]; then
		echo "check.sh: no key for llama.cpp found in $ORCMAN_CHECK_AUTH_FILE" >&2
		exit 2
	fi
	# Into this process's environment for the length of the run: not echoed, not
	# written anywhere, not left behind.
	ORCMAN_CHECK_KEY=$key
	export ORCMAN_CHECK_KEY
fi

echo "checking router ${ORCMAN_CHECK_BASE_URL}${ORCMAN_CHECK_KEY:+ with an API key}${ORCMAN_CHECK_MODEL:+, model ${ORCMAN_CHECK_MODEL}}${ORCMAN_CHECK_OVERFLOW:+, including an over-long prompt}"

cd "$(dirname "$0")"
go test -tags routercheck -count=1 -v ./internal/model/ "$@"
