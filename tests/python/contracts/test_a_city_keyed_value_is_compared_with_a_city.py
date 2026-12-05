"""A value keyed by a city is compared with a city, read over every comparison (v1.0.9, v1.41).

"A city's gate is that city": a territory is a whole city (`territory_key`, v1.33.0) and a realm
capital's channel belongs to the capital (`hub["location"]`, v0.21.6), so a place compared with
either is first resolved to its city through `city_of_place` - the engine's `cityOf`, twinned -
or a cultivator at the capital's South Gate, or in one of its districts, is told they are somewhere
else. Most exact comparisons of two places in the bot are meant (the same room as an NPC, a sect's
own gate, a private key), so a walk over every `==` between two locations would need every hit
hand-checked, which v1.0.1 says is not a gate. The class this reads is the one where exact is
always wrong: one side is a value the game keys by a city.

The v1.41 inventory found two such comparisons left raw, both fixed here: the realm-capital channel
refused a line typed from the capital's own gate (the presence role, which does resolve the city,
had let the cultivator see the channel), and an event scene's Systems button hid a territory war
from anybody standing in one of the city's districts.

A side is resolved when it is a call of a resolver, or a name the same function assigned from one.
"""
from __future__ import annotations

import ast
import unittest

from tests.support import PROJECT_ROOT

APP = PROJECT_ROOT / "app"
# The functions that answer a place's city: the twin of the engine's cityOf and its two older
# copies in the bot, and the capital lookup built on it.
RESOLVERS = {"city_of_place", "_city_of", "_city_of_location", "realm_hub_by_location", "presence_world_for"}


def _key(node: ast.AST) -> str | None:
    """The string key of `x["k"]` or `x.get("k", ...)`, with the receiver's name."""
    if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr == "get" and node.args:
        if isinstance(node.args[0], ast.Constant) and isinstance(node.args[0].value, str):
            return node.args[0].value
    if isinstance(node, ast.Subscript) and isinstance(node.slice, ast.Constant) and isinstance(node.slice.value, str):
        return node.slice.value
    return None


def _receiver(node: ast.AST) -> str:
    inner = node.func.value if isinstance(node, ast.Call) else getattr(node, "value", None)
    return inner.id if isinstance(inner, ast.Name) else ""


def is_city_keyed(node: ast.AST) -> bool:
    """A read of a value the game keys by a city, unwrapped from `str(... or "")`."""
    while True:
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id == "str" and node.args:
            node = node.args[0]
        elif isinstance(node, ast.BoolOp):
            node = node.values[0]
        else:
            break
    key = _key(node)
    if key == "territory_key":
        return True
    return key == "location" and "hub" in _receiver(node).lower()


def _calls_a_resolver(node: ast.AST) -> bool:
    return any(isinstance(n, ast.Call) and getattr(n.func, "id", getattr(n.func, "attr", "")) in RESOLVERS
               for n in ast.walk(node))


def raw_city_comparisons(tree: ast.AST, path: str) -> list[str]:
    offenders = []
    for fn in ast.walk(tree):
        if not isinstance(fn, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        resolved = {
            target.id for node in ast.walk(fn) if isinstance(node, ast.Assign) and _calls_a_resolver(node.value)
            for target in node.targets if isinstance(target, ast.Name)
        }
        for node in ast.walk(fn):
            if not isinstance(node, ast.Compare) or not any(isinstance(op, (ast.Eq, ast.NotEq)) for op in node.ops):
                continue
            sides = [node.left, *node.comparators]
            if not any(is_city_keyed(side) for side in sides):
                continue
            others = [side for side in sides if not is_city_keyed(side)]
            if all(_calls_a_resolver(side) or (isinstance(side, ast.Name) and side.id in resolved) for side in others):
                continue
            offenders.append(f"{path}:{node.lineno}: {ast.unparse(node)[:120]}")
    return offenders


class TheReaderWorks(unittest.TestCase):
    def test_it_sees_the_shape_it_forbids(self):
        planted = ast.parse(
            "def raw(c, wars):\n"
            "    here = c.get('location')\n"
            "    return [w for w in wars if str(w.get('territory_key') or '') == here]\n"
            "def resolved(c, wars, L):\n"
            "    city = city_of_place(c.get('location'), L)\n"
            "    return [w for w in wars if str(w.get('territory_key') or '') == city]\n"
            "def inline(c, hub_record, L):\n"
            "    return city_of_place(c.get('location'), L) != str(hub_record.get('location', ''))\n"
            "def hub_raw(c, hub_record):\n"
            "    return str(c.get('location', '')) != str(hub_record.get('location', ''))\n"
            "def unrelated(c, npc):\n"
            "    return c.get('location') == npc.get('location')\n"
        )
        offenders = raw_city_comparisons(planted, "planted.py")
        self.assertEqual([line.split(":")[1] for line in offenders], ["3", "10"],
                         f"wanted the raw territory and hub comparisons only, got {offenders}")


class EveryCityKeyedComparisonResolvesThePlace(unittest.TestCase):
    def test_no_place_is_compared_raw_with_a_city_keyed_value(self):
        offenders, seen = [], 0
        for path in sorted(APP.rglob("*.py")):
            tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
            seen += sum(1 for node in ast.walk(tree) if isinstance(node, ast.Compare)
                        and any(is_city_keyed(side) for side in [node.left, *node.comparators]))
            offenders += raw_city_comparisons(tree, str(path.relative_to(PROJECT_ROOT)))
        self.assertGreaterEqual(seen, 2, "the walk saw almost no city-keyed comparisons; the reader is broken, not the tree")
        self.assertEqual(offenders, [], (
            "a place is compared raw with a value keyed by a city, so a cultivator at the city's gate or in "
            "one of its districts is told they are elsewhere - resolve it through city_of_place first"))
