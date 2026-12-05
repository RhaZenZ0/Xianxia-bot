"""Hidden is hidden for every consumer, read over every consumer (v1.41).

`world_history_events` carries a visibility on every row - `public`, `participant`, `faction`,
`hidden` - and the three repository readers that serve it are documented as supersets:
`get_structured_world_history` "deliberately returns a superset", `search_world_history` leaves the
filter to the retriever, `list_world_history` returns everything. The rule (v1.0.13, rc.24) is that
each consumer filters before it scores or prints a row, and until v1.41 it was held one consumer at
a time: the RAG's retrieval and the rumour page each had their own instance test, and a fourth
caller written tomorrow would have had none. An unfiltered caller is a leak that looks like a
feature: it reads back a robbery nobody witnessed.

This walks every call of a superset reader under `app/` by AST and asks one question of the
function that makes it: does it read a row's visibility, or hand the rows to a function that does?
The filters are discovered, not listed - a filter is any function under `app/` that compares a
row's `"visibility"` - so the gate holds the rule and not the names it is written under today.

Two places may read without filtering, and both say why:

- `app/database/`, where the readers themselves live;
- `app/dashboard/`, the GM's control plane, which is behind `DASHBOARD_TOKEN` and whose "Deeds &
  Fates" page exists to show a GM the hidden rows no player sees. Its reads are SQL through Go
  query sessions rather than these methods, so the second check below is where it is exempted.

The second check holds the other door: no module outside those two names the table in SQL of its
own, so a consumer cannot step round the readers and their filters.
"""
from __future__ import annotations

import ast
import unittest

from tests.support import PROJECT_ROOT

APP = PROJECT_ROOT / "app"
SUPERSET_READERS = {"get_structured_world_history", "search_world_history", "list_world_history"}
# Where a read needs no filter, and why (see the module docstring).
UNFILTERED_BY_DESIGN = ("app/database/", "app/dashboard/")


def _functions(tree: ast.AST):
    for node in ast.walk(tree):
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            yield node


def _own_nodes(function: ast.AST):
    """Every node of a function's own body, not of a function nested inside it."""
    stack = list(ast.iter_child_nodes(function))
    while stack:
        node = stack.pop()
        yield node
        if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            stack.extend(ast.iter_child_nodes(node))


def reads_visibility(function: ast.AST) -> bool:
    """Whether the function looks a row's `"visibility"` up: `row.get("visibility")`,
    `row["visibility"]`. A SQL string that names the column is not a read of a row."""
    for node in _own_nodes(function):
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr == "get":
            if node.args and isinstance(node.args[0], ast.Constant) and node.args[0].value == "visibility":
                return True
        if isinstance(node, ast.Subscript) and isinstance(node.slice, ast.Constant) and node.slice.value == "visibility":
            return True
    return False


def called_names(function: ast.AST) -> set[str]:
    names = set()
    for node in _own_nodes(function):
        if isinstance(node, ast.Call):
            if isinstance(node.func, ast.Attribute):
                names.add(node.func.attr)
            elif isinstance(node.func, ast.Name):
                names.add(node.func.id)
    return names


def unfiltered_readers(trees: dict[str, ast.AST]) -> tuple[list[str], set[str], int]:
    """(offenders, the filters discovered, how many reader calls were seen)."""
    filters = {fn.name for tree in trees.values() for fn in _functions(tree) if reads_visibility(fn)}
    offenders, seen = [], 0
    for path, tree in sorted(trees.items()):
        if path.startswith(UNFILTERED_BY_DESIGN):
            continue
        for fn in _functions(tree):
            calls = called_names(fn)
            readers = calls & SUPERSET_READERS
            if not readers:
                continue
            seen += len(readers)
            if reads_visibility(fn) or calls & filters:
                continue
            offenders.append(f"{path}: {fn.name} reads {', '.join(sorted(readers))}")
    return offenders, filters, seen


def _app_trees() -> dict[str, ast.AST]:
    return {
        str(path.relative_to(PROJECT_ROOT)): ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
        for path in sorted(APP.rglob("*.py"))
    }


class TheReaderWorks(unittest.TestCase):
    def test_it_sees_the_shape_it_forbids(self):
        planted = {
            "app/bot/leaks.py": ast.parse(
                "async def leaks(db):\n"
                "    rows = await db.get_structured_world_history(location='x')\n"
                "    return [row['title'] for row in rows]\n"
            ),
            "app/bot/filters.py": ast.parse(
                "async def inline(db):\n"
                "    rows = await db.list_world_history(limit=5)\n"
                "    return [r for r in rows if str(r.get('visibility') or 'public') == 'public']\n"
                "def only_public(rows):\n"
                "    return [r for r in rows if r['visibility'] == 'public']\n"
                "async def through(db):\n"
                "    return only_public(await db.search_world_history('q'))\n"
            ),
            "app/dashboard/gm.py": ast.parse(
                "async def gm_page(db):\n"
                "    return await db.list_world_history(limit=5)\n"
            ),
        }
        offenders, filters, seen = unfiltered_readers(planted)
        self.assertEqual(offenders, ["app/bot/leaks.py: leaks reads get_structured_world_history"])
        self.assertIn("only_public", filters)
        self.assertEqual(seen, 3, "the planted dashboard read is exempt and is not counted")


class EveryHistoryReaderFilters(unittest.TestCase):
    def test_every_consumer_of_a_superset_reader_filters_by_visibility(self):
        offenders, filters, seen = unfiltered_readers(_app_trees())
        self.assertGreaterEqual(seen, 4, "the walk saw fewer reader calls than the tree is known to make; "
                                         "the reader is broken, not the tree")
        self.assertIn("_history_allowed", filters, "the narrator's own filter no longer reads a row's visibility")
        self.assertEqual(offenders, [], (
            "these read world history through a reader documented as a superset and never look at a "
            "row's visibility, nor hand the rows to a function that does - a hidden row reaches whatever "
            "they print or score"))

    def test_no_consumer_reads_the_history_table_round_the_readers(self):
        offenders = []
        for path in sorted(APP.rglob("*.py")):
            relative = str(path.relative_to(PROJECT_ROOT))
            if relative.startswith(UNFILTERED_BY_DESIGN):
                continue
            tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
            docstrings = {
                id(node.body[0].value) for node in ast.walk(tree)
                if isinstance(node, (ast.Module, ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef))
                and node.body and isinstance(node.body[0], ast.Expr) and isinstance(node.body[0].value, ast.Constant)
            }
            for node in ast.walk(tree):
                if (isinstance(node, ast.Constant) and isinstance(node.value, str) and id(node) not in docstrings
                        and "world_history_events" in node.value
                        and any(word in node.value.upper() for word in ("SELECT ", "FROM ", "JOIN "))):
                    offenders.append(f"{relative}:{node.lineno}")
        self.assertEqual(offenders, [], (
            "SQL over world_history_events outside app/database and the GM dashboard steps round the "
            "readers and every filter a consumer is held to"))
