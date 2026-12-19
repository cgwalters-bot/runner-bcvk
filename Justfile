# CI's check job: format, vet, lint, race-enabled tests and a build. Needs
# no credential or KVM; go may fetch modules on the first run. The race
# detector needs cgo, so a C compiler.
check:
    test -z "$(gofmt -l .)"
    go mod tidy -diff
    go vet ./...
    go tool staticcheck ./...
    go test -race ./...
    go build -o /dev/null .

fmt:
    gofmt -w .

# The forge's shared workflow check (cgwalters-forge/actions, lint/README.md):
# actionlint, zizmor and the runner-label policy, versions pinned there.
# ACTIONS_PATH is a checkout of that repository.
workflows-check:
    just --justfile "{{env_var('ACTIONS_PATH')}}/lint/Justfile" --working-directory . check
