# 0059: A spec of the upload, checked in every state and against the code

- Status: Superseded by 0060 in the version of goint and in how the runs of the replay are chosen; the rest stands
- Date: 2026-12-31

## Context

[ADR 0040](0040-scenario-tests-for-concurrent-logic.md) tests the logic that runs concurrently with scenarios made at random. They try many orders of events, differently each time, and not all of them. It rejected a formal model: a model checker checks the model, and keeping the model true to the code is work that the tests do not need.

[goint](https://github.com/ymmt2005/goint) changes what that costs. It is a model checker for specs in [Quint](https://quint.sh), one program written in Go, that visits the states of a small model in less than a second. Its package `mbt` gives a Go test runs of the spec with the state after each step, so that a test can make them happen in the code and compare. And a comment in the spec can take a rule away to show that a property notices (a mutant), which is what ADR 0040 does by hand with the code.

## Decision

The upload has a spec, `spec/upload.qnt`, and three things are checked with it.

1. **The design, in every state.** `goint check` (`make spec`, and in CI) visits every state of the model: its invariants are true in each, and its two temporal properties hold in every run. Each invariant and property has a mutant that breaks it.
2. **The code against the spec.** `TestUploaderFollowsTheSpec` replays runs of the spec in the real uploader and compares both after each step. The storage service of the test answers a request when the run says so, and `testing/synctest` says when the uploader has come to rest.
3. **The test itself.** As for the scenario tests, bugs were put into the uploader on purpose before the test was trusted.

The spec is read by the test from the repository, with no generated file in between. goint is a tool of `go.mod` (`go tool goint`), so that the checker and `mbt` are the same version everywhere. That version is a commit of goint's main branch: mutants as comments are not in a release yet. goint needs Go 1.27, and the module moves to it.

The scenario tests stay. They run the goroutines, the files of parts and writes of any size, which the model does not have. The model has every order of the events, which they do not.

Only the upload has a spec. It is where the most events meet: writes out of order, parts on their way, every request able to fail, the connection able to end.

## Consequences

- The rules of an upload are in one place, each with a name, and a change of the uploader that breaks one fails `go test` with the run that shows it.
- The spec and the code cannot drift apart unnoticed, in what the test compares: what is stored, the requests that wait, and the fields of the uploader while no call holds its mutex.
- The spec found no bug in the uploader. Writing it found three mistakes in the model, which is what the two checks are for: the checker showed a second abort, where the code does nothing for an upload that has failed already; the replay showed that the close ends the context of the requests, and that nothing could happen after the close.
- The replay has the runs that goint chooses: together they have every value of `kind`, a record of the spec that says what makes two steps different. Of the first 11 bugs put into the uploader, the first runs missed three, because `kind` did not tell a block that is held from another, parts confirmed out of their order from those in order, or a call after the close from one before it. `kind` has them now, and of 15 bugs all are noticed. A bug of a kind that `kind` does not name can still pass the replay.
- The model is small, and a bug that needs more than six blocks, three parts or two blocks held is not in it.
- Not in the model: where a slot is free and the context is done at once, Go chooses, so the model has both ways and the replay leaves them out. A completion whose answer is lost while the context ends, after which the object cannot be looked at: the close then fails for a file that is stored, and nothing can be done about it. An upload that the storage service created without the answer arriving: it is left for the storage service to expire.
- The spec is a second description of the uploader, in another language, and a change of the uploader is a change of both.
- goint is young, and pinned to a commit that is not released. `go.mod` gets it and its one dependency, for the test and the tool only: a program that embeds sssftp does not build them.
- Go 1.26 is no longer supported.
- Rejected: TLA+ with TLC. It needs Java and seconds to start, and has no tie to the code.
- Rejected: files of histories written by `goint generate` and read by the test. They would not need goint in `go.mod`, but they are 3,800 steps of generated JSON to keep up to date.
- Not decided: specs for the download, the copy in parts and the shutdown of a connection.
