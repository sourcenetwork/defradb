# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What is DefraDB

DefraDB is a decentralized, peer-to-peer document database built on MerkleCRDTs and IPLD. It uses a GraphQL-compatible query language (DQL), supports schema versioning with lens-based migrations, and provides relationship-based access control. The main branch is `develop`.

## Build & Development Commands

```bash
make build                    # Build binary to build/defradb
make install                  # Install to $GOPATH/bin
make test                     # Run all tests (uses gotestsum, requires: make deps:test)
make lint                     # Run all linters (requires: make deps:lint-go)
make lint:fix                 # Auto-fix lint issues
make mocks                   # Regenerate mockery mocks
make tidy                    # go mod tidy
```

### Running specific tests

```bash
# Single test
go test ./internal/db/... -run TestSpecificName -race -shuffle=on -timeout 10m

# Single package
go test ./internal/planner/... -race -shuffle=on -timeout 10m

# Integration tests with different client types
DEFRA_CLIENT_HTTP=true go test ./...    # Via HTTP client
DEFRA_CLIENT_CLI=true go test ./...     # Via CLI client
DEFRA_MUTATION_TYPE=gql go test ./...   # Via GraphQL mutations
DEFRA_BADGER_MEMORY=true go test ./...  # With in-memory Badger store
```

Test flags used by the project: `-race -shuffle=on -timeout 10m`

## Conventions

### Code Comments
Be intentional with code comments, do not use them for self-evident code, do not overuse them. All public functions/methods/types should have comments, however do not include unnecessary internal details of the function/method/type, or anything about the prompt/context that required or needed that function/method/type, the comment should only be related to what its doing and any developer invariants/preconditions. Don't use back to back comments within a function unless necessary, instead use a single SHORT and succinct comment describing the logical block of code. The goal should be to use as few comments but no fewer than necessary, comments are good, but comments can be noisy, limit the noise.

### Commit messages

Conventional Commits format: `<type>: <description>` where type is one of: `feat`, `fix`, `tools`, `docs`, `refactor`, `test`, `ci`, `chore`, `bot`.

### License header

Every Go source file must have this header:

```go
// Copyright <YEAR> Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.
```

### Error definitions

Errors follow a two-tier pattern per package. Unexported string constants for messages, exported `var` errors wrapping them:

```go
const errSomethingFailed string = "something failed"
var ErrSomethingFailed = errors.New(errSomethingFailed)
```

Use `errors.Wrap(msg, inner, errors.NewKV("key", val))` for wrapping with context. Import from `github.com/sourcenetwork/defradb/errors`, not the stdlib.

### Lint rules

- Max line length: 120 characters
- Config at `tools/configs/golangci.yaml` (source code) and `tools/configs/golangci-tests.yaml` (tests)

## Architecture

### Request pipeline

```
HTTP/CLI → GraphQL Parser → Request Mapper → Query Planner → Plan Nodes → Storage
```

1. **Entry points** (`http/`, `cli/`): HTTP handlers or Cobra CLI commands call into the `client.TxnStore` interface
2. **Parser** (`internal/request/graphql/`): Parses DQL (GraphQL-compatible) strings into request AST
3. **Mapper** (`internal/planner/mapper/`): Transforms parsed requests into plan-executable `Select`/`Mutation` structs, linking fields to collection schemas
4. **Planner** (`internal/planner/`): Builds a Volcano-model iterator tree of `planNode`s. Each node implements `Next()`/`Value()`/`Close()`. Leaf nodes are scans (collection, index, SE); intermediate nodes are filter, order, limit, join, aggregate, etc.
5. **DB layer** (`internal/db/`): Orchestrates collections, transactions, CRDT merging, events, locking. The `DB` struct implements `client.TxnStore`
6. **Storage** (`internal/datastore/`): Multi-store architecture—Blockstore (IPLD blocks), Datastore (materialized docs), Headstore (version heads), Systemstore (metadata)

### Key packages

| Package | Purpose |
|---------|---------|
| `client/` | Public interfaces (`TxnStore`, `Collection`, `P2P`, `Txn`) and types (`Document`, `FieldKind`, etc.) |
| `internal/db/` | Core database implementation, collection CRUD, merging, views, lenses |
| `internal/planner/` | Query planner and Volcano-model execution nodes |
| `internal/request/` | GraphQL/DQL parsing |
| `internal/core/crdt/` | CRDT types: LWW (scalars), Counter, Field, Doc, Collection |
| `internal/keys/` | Key encoding for datastore. `Key` and `Walkable` interfaces. Types: `DatastoreKey`, `HeadstoreKey`, `PeerstoreKey`, etc. |
| `internal/datastore/` | Storage abstraction over Badger/LevelDB/Memory |
| `internal/core/block/` | IPLD block encoding with signatures and encryption |
| `node/` | Node lifecycle, P2P networking, store backend selection |
| `acp/` | Access Control—DAC (document-level) and NAC (node-level) |
| `event/` | Event bus (pub/sub) for Update, Merge, MergeComplete, Replicator events |
| `http/` | REST/GraphQL HTTP handlers |
| `cli/` | Cobra-based CLI commands |

### Views and Lenses

- **Views** (`internal/db/view.go`): Defined by a GQL query + SDL schema + optional lens transform. Can be materialized (cached) or computed on-demand.
- **Lenses** (`internal/db/lens.go`): WASM-based data transformation modules for schema migration between collection versions. Content-addressed by CID.

## Integration Test Framework

Tests use an action-based declarative framework built on [testo](https://github.com/sourcenetwork/testo/). Each test is a `TestCase` with a sequence of actions:

```go
func TestQuerySimple(t *testing.T) {
    test := testUtils.TestCase{
        Actions: []any{
            &action.AddDoc{
                Doc: `{"Name": "John", "Age": 21}`,
            },
            &action.Request{
                Request: `query { Users { Name Age } }`,
                Results: map[string]any{
                    "Users": []map[string]any{
                        {"Name": "John", "Age": int64(21)},
                    },
                },
            },
        },
    }
    executeTestCase(t, test)
}
```

Key actions: `AddDoc`, `UpdateDoc`, `DeleteDoc`, `Request`, `AddCollection`, `AddDACPolicy`, `Restart`, `ConnectPeers`, `AddReplicator`, `AddView`, `RefreshView`, `SetMigration`.

Tests execute across different configurations via **complexity multipliers** controlled by environment variables (client type, mutation type, storage backend, etc.). A single test declaration covers the full configuration matrix.
