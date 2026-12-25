# selecto-go-repo

Governed repository and editable **cone** layer for [`selecto-go`](https://github.com/seeken/selecto-go) and [`selecto-go-updato`](https://github.com/seeken/selecto-go-updato).

## Two Explicit Query Modes, One Nested Shape

- **Read-only (`Rows`, `Row`, `FindRow`):** Returns plain nested `map[string]any` trees (apex fields + nested read-only rims + child arrays) with zero cone mutation overhead. Supports `SelectExpr`, `GroupBy`, `Distinct`, and arbitrary filters; see [What a Row Holds](#what-a-row-holds).
- **Editable cones (`Cones`, `FindCone`, `CreateCone`):** Returns `*repo.Cone` handles carrying an immutable baseline snapshot, opaque `RowRevision()` tokens for optimistic concurrency, and an explicit selection boundary. Only selected writable fields and selected owned child collections can be mutated; rims stay read-only, omitted children fail closed unless `AllowDelete: true` or explicit `{"create", "update", "delete"}` deltas are supplied, and child-only updates compile to a `ReferenceOnly` anchor root so parent `BEFORE UPDATE` triggers never fire.

## What a Row Holds

- **Keys:** The primary key is added to a selection of plain fields, and the parent key of a child collection is added to any selection, so that children can be matched to their parent. If the domain withholds that key, it is read for this and not added. Nothing is added to grouped, distinct or aggregated rows: there, a child collection needs its parent key in the selection.
- **`GroupBy`:** Every other selected field, and every field in `OrderBy`, must be grouped or inside an aggregate. A field is also accepted when the primary key of its own relation is grouped. Without a selection, the grouped fields are selected.
- **`Distinct`:** Returns each combination of the selected fields once, before `Limit` and `Offset`. Rows can only be ordered by a selected field. A computed output (`SelectExpr` with anything but a field) needs a `GroupBy` whose fields are all selected.
- **Names:** Each output has a name of its own. Two outputs with one name, such as an alias equal to a relationship, are refused; rename one with `As`.
- **Child collections:** They hold the rows that the parent's association joins, including its `where`, `conditions` and scope keys. Compared fields, scope keys and bridges need the association to have an entry in the domain's `joins`.
- **Tenants of children:** If both domains declare a `tenant_field`, a collection holds only children that have their parent's tenant. In a session `WithUnscoped`, the two columns are read to compare them, and are not returned unless they are selected. There, grouped rows with such a collection need the parent's `tenant_field` or primary key in their groups.
- **Withheld fields:** A field that the domain hides, internalizes or redacts is not in a row or cone without a selection. `Rows` still returns such a field of the root or a to-one relation if host code selects it by name, and `Where` and `SelectExpr` can read it. A cone, and a field of a child collection, cannot select it (`repo_query_not_updatable`), and `OrderBy` refuses it (`repo_invalid_argument`). A cone still writes it if the domain lets it. The primary key of the domain must be public, and so must the primary key of a selected child collection and its key to the parent. What counts for a child is the parent's domain: its schema, `columns` and `redact_fields`.
- **`Row`:** Refuses a query that matches several rows. `Limit(1).Row` returns the first one.

A selection that breaks one of these rules fails with `repo_invalid_argument`, and its details name the field, output or relationship.

## Writing Child Collections

A write keeps every child inside its association, so a stored child is always one that the collection then holds. The rule covers fixed values (`where`), compared fields (`conditions`), authored scope keys and join tables. It holds for `Update` and for the nested collections of `CreateCone`, and a refusal leaves the parent and all children as they were.

| Write | Refusal |
| --- | --- |
| A new or changed child does not meet the `where` or `conditions` as it is stored | `cardinality_mismatch` (409) |
| A changed or deleted child is not, or no longer, in the association | `cardinality_mismatch` (409) |
| A new or changed child has another scope key than its parent | `query_rule_violation` (422) |
| A new child lacks a scope key, or a new parent the one that its new children are compared with | `repo_missing_required_field` (422), before the first statement |
| The session may not read the parent that the children are compared with | `missing_tenant_scope` (403), before the first statement |

- Nothing fills in a value from the association. The stored child counts: one without `status` below `where: {"status": "open"}` is stored only if the database's default is `open`.
- A new child may give its own tenant. A session with a tenant stores its own, and refuses another one in an update with `repo_scope_change_forbidden` (403).
- If both domains declare a `tenant_field`, a session `WithUnscoped` writes only children that have their parent's tenant. A new child then has to give it: without one it is refused with `repo_missing_required_field`, and with another one with `tenant_mismatch` (403), or `repo_scope_change_forbidden` if the cone holds the parent's tenant.
- When one update changes the parent's compared field too, the children are compared with the new value.
- A new child has no row in a join table yet, so a collection that goes over one takes updates and deletes only. The same holds if the child's domain does not declare its scope key. The statement that changes or deletes a child of such a collection contains the association as a condition, so a child that another session takes out of it meanwhile is refused with `cardinality_mismatch`. There are two limits. If the same update also writes the join table, as a collection of its own, the children are compared only just before the write. And on PostgreSQL, a role that may delete children but not update them cannot lock the child first: if its delete has to wait for another session's change of that row, it does not see what that session changed in other rows.
- Below the first level, `CreateCone` compares scope keys with one parent value per collection. Parents with different values are refused with `repo_invalid_argument`.

## Tenants

A session has a tenant (`WithTenant`), or says that it has none (`WithUnscoped`). With a tenant, every domain that a query or write uses must declare the column that holds it, `source.tenant_field`. Any other domain is refused with `missing_tenant_scope` (HTTP 403) before the first statement. This holds for `Rows`, `Row`, `FindRow`, `Cones`, `FindCone`, `CreateCone` and `Session.Engine`, and for the domain of each selected child collection. There is one exception, below. A to-one relation is part of its root's domain: its rows are limited if its schema declares a tenant field.

A child collection without a tenant column may be read with its parent, at any depth, if the parent's rows are limited to the tenant and own the children:

```json
"relationships": {"notes": {"ownership": "owned", "parent_key": "id", "child_key": "order_id", "cardinality": "many", "enabled": true, "domain": {}}}
```

- `ownership` is `owned`, `child_key` is declared, and the association, if there is one, uses the same keys without a join table.
- `parent_key` is the parent's primary key, or a field that is an upsert conflict target by itself. Two tenants' parents could share any other key, and so their children.

  For a globally unique order number, declare `"conflict_targets": [["number"]]`
  under `writes.operations.upsert`. A number reused across tenants cannot
  identify a parent for a child write. Use the primary key for that write.
- The parent declares its tenant column, or is held in the same way by its own parent and is not marked `writes.scope.shared`.

A child that declares a tenant column is limited by that column as well. The rows are reached only through the parents that the query returned; the child's domain is still refused on its own.

For any other domain without a tenant column:

- If its rows belong to tenants, declare the column.
- If all tenants share the table, read it with an unscoped session. An unscoped session limits no domain, so keep it apart from the session that reads tenants' rows:

```go
orders, err := repo.NewSession(adapter, repo.WithTenant(7))
lookups, err := repo.NewSession(adapter, repo.WithUnscoped())

rows, err := ordersRepo.Query(orders).Select("number", "items.sku").Rows(ctx)
names, err := currenciesRepo.Query(lookups).Select("code", "name").Rows(ctx)
```

- To write a shared table with a tenant, declare `"writes": {"scope": {"shared": true}}` in its domain. `CreateCone` then returns the stored root fields from the write itself, without child collections, to-one relations or a row revision, because the session may not read the table. If the domain declares `row_revision`, an update of that cone needs `UpdateOptions.IfMatch`.

`Session.RunTransaction` applies the database context declarations of the session's adapter. With a tenant binding, the session's tenant is compared with the context before the transaction begins. An unscoped session names no tenant, so there a binding refuses the transaction unless `TransactionOptions.Tenant` is set. A call on a session that is already in a transaction joins it and takes empty `TransactionOptions`: any option there is refused with `repo_invalid_argument`.

### Migrating

Sessions with a tenant used to read and write a domain without a tenant column unlimited. For each domain that `missing_tenant_scope` names, choose one of the three ways above.

## HTTP Helpers (`repo/repohttp`)

Zero-dependency `net/http` helpers map every refusal code (`repo.HTTPStatus`) to canonical statuses (`403`, `404`, `409`, `412`, `422`, `428`) and validate strong `If-Match` / `ETag` revision headers.

## Development & Verification

```bash
mise run verify
mise run pg:ram:start && mise run test:pg && mise run pg:ram:stop && mise run pg:ram:status
```
