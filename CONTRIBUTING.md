# Contributing

Small service, small surface. Keep it that way.

- One behavior change per commit, with the reason in the message.
- New behavior comes with a check in `smoke.sh` that fails before the change.
- `gofmt` and `go vet -tags lius ./...` must pass.
- Anything that makes a write lose data, return a wrong result, or weaken a commit is out of scope.
- The body-size caps are a design decision, not a limit to raise. Longer text belongs in a document store.

## Reproducing the benchmarks

```sh
CGO_ENABLED=0 go build -tags lius -trimpath -o memvault .
./memvault -dir /tmp/bench -bench
```

Numbers in `BENCHMARKS.md` come from a single run per configuration; treat them as
orders of magnitude rather than precise constants.
