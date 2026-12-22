# selecto-go-repo

Governed repository and editable **cone** layer for [`selecto-go`](https://github.com/seeken/selecto-go) and [`selecto-go-updato`](https://github.com/seeken/selecto-go-updato).

## Two Explicit Query Modes, One Nested Shape

- **Read-only (`Rows`, `Row`, `FindRow`):** Returns plain nested `map[string]any` trees (apex fields + nested read-only rims + child arrays) with zero cone mutation overhead. Supports `SelectExpr`, `GroupBy`, `Distinct`, and arbitrary filters.
- **Editable cones (`Cones`, `FindCone`, `CreateCone`):** Returns `*repo.Cone` handles carrying an immutable baseline snapshot, opaque `RowRevision()` tokens for optimistic concurrency, and an explicit selection boundary. Only selected writable fields and selected owned child collections can be mutated; rims stay read-only, omitted children fail closed unless `AllowDelete: true` or explicit `{"create", "update", "delete"}` deltas are supplied, and child-only updates compile to a `ReferenceOnly` anchor root so parent `BEFORE UPDATE` triggers never fire.

## HTTP Helpers (`repo/repohttp`)

Zero-dependency `net/http` helpers map every refusal code (`repo.HTTPStatus`) to canonical statuses (`403`, `404`, `409`, `412`, `422`, `428`) and validate strong `If-Match` / `ETag` revision headers.

## Development & Verification

```bash
mise run verify
mise run pg:ram:start && mise run test:pg && mise run pg:ram:stop && mise run pg:ram:status
```
