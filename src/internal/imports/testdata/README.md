# Import manifest fixtures

Synthetic `skein-import/v1` manifests used by the import tests. Titles and
descriptions are generated filler text. Everything else is part of the
reference: priorities, labels, parent links and edges. Every `blocks` edge
goes from a later item to an earlier one, so the blocks graph is acyclic, and
no edge joins an item to its own parent.

In the tables and notes below, a group is an item with `type: feature`, and
the tasks are its direct children, of types `bug`, `chore` and `task`.

| File | Bytes | SHA-256 | Items | Parent→child pairs | `blocks` edges | Depth |
|---|---|---|---|---|---|---|
| `sc001-scale.json` | 1507179 | `e1515c23768219959a93de19e6c29719ec3116677dbfd2a36e93c88e9973534c` | 160 (1 epic, 19 groups, 140 tasks) | 159 | 450 | 3 |
| `sc010-tree.json` | 45206 | `9edc18ff2ca3c9b3ae617dbe610c4eb5ff33ebd25f32ecdd0bef26284b9d3c17` | 87 (1 epic, 22 groups, 64 tasks) | 86 | 288 | 3 |
| `custom-roots.json` | 1539 | `660a1c69f8c1876ae106969cfe4f2b167a02a06a51b991ebfada8324b3103658` | 6 | 4 | 1 | 2 |

- `sc001-scale.json` — the scale reference: about 1.5 MB, mostly item
  descriptions. Every item has a priority and labels.
- `sc010-tree.json` — the full-tree reference: an epic, 22 groups under it,
  64 tasks spread over the groups; 18 `blocks` edges between groups and 270
  between tasks. Every item has a priority and labels.
- `custom-roots.json` — for a project in `custom` id mode with the id prefix
  `cfx`: root `p` with the explicit id `cfx-1` and three children without ids,
  and a separate root `p1` with the explicit id `cfx-1.1` and one child. The
  children of `cfx-1` therefore start at `cfx-1.2`.

## Using the fixtures

The SHA-256 values above describe the committed files only; the files on
disk are never edited by a test.

Project names are unique within a space and id prefixes are unique across the
whole database, so each test creates its own project (in its own space or
under a unique name). A test may replace, in memory, the `project` value and
the `cfx` prefix (in the `id` values and in `project`) before it sends the
manifest. Such a test computes the expected SHA-256 itself, from the bytes it
sent.
