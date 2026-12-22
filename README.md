# selecto-go-repo

Governed repository and editable **cone** layer for [`selecto-go`](https://github.com/seeken/selecto-go) and [`selecto-go-updato`](https://github.com/seeken/selecto-go-updato).

## Two Explicit Query Modes, One Nested Shape

- **Read-only (`Rows`, `Row`, `FindRow`):** Returns plain nested `map[string]any` trees (apex fields + nested read-only rims + child arrays) with zero cone mutation overhead. Supports `SelectExpr`, `GroupBy`, `Distinct`, and arbitrary filters; see [What a Row Holds](#what-a-row-holds).
- **Editable cones (`Cones`, `FindCone`, `CreateCone`):** Returns `*repo.Cone` handles carrying an immutable baseline snapshot, opaque `RowRevision()` tokens for optimistic concurrency, and an explicit selection boundary. Only selected writable fields and selected owned child collections can be mutated; rims stay read-only, omitted children fail closed unless `AllowDelete: true` or explicit `{"create", "update", "delete"}` deltas are supplied, and child-only updates compile to a `ReferenceOnly` anchor root so parent `BEFORE UPDATE` triggers never fire.

## What a Row Holds

- **Keys:** The primary key is added to a selection of plain fields, and the parent key of a child collection is added to any selection, so that children can be matched to their parent. Nothing is added to grouped, distinct or aggregated rows: there, a child collection needs its parent key in the selection.
- **`GroupBy`:** Every other selected field, and every field in `OrderBy`, must be grouped or inside an aggregate. A field is also accepted when the primary key of its own relation is grouped. Without a selection, the grouped fields are selected.
- **`Distinct`:** Returns each combination of the selected fields once, before `Limit` and `Offset`. Rows can only be ordered by a selected field. A computed output (`SelectExpr` with anything but a field) needs a `GroupBy` whose fields are all selected.
- **Names:** Each output has a name of its own. Two outputs with one name, such as an alias equal to a relationship, are refused; rename one with `As`.
- **Child collections:** They hold the rows that the parent's association joins, including its `where`, `conditions` and scope keys. Compared fields, scope keys and bridges need the association to have an entry in the domain's `joins`.
- **`Row`:** Refuses a query that matches several rows. `Limit(1).Row` returns the first one.

A selection that breaks one of these rules fails with `repo_invalid_argument`, and its details name the field, output or relationship.

## HTTP Helpers (`repo/repohttp`)

Zero-dependency `net/http` helpers map every refusal code (`repo.HTTPStatus`) to canonical statuses (`403`, `404`, `409`, `412`, `422`, `428`) and validate strong `If-Match` / `ETag` revision headers.

## Development & Verification

```bash
mise run verify
mise run pg:ram:start && mise run test:pg && mise run pg:ram:stop && mise run pg:ram:status
```
