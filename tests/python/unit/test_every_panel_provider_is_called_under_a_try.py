"""A panel provider never raises, read over every provider the hubs register (v1.0.10, v1.41).

A line drawn beside everything else a panel shows - the Here line, the hidden doors, the menu's
facts, the curriculum's padlocks, a confirm's note - costs the line when it fails, never the card.
`app/bot/hubs.py` sits below `runtime` and cannot reach the game itself, so each such line is a
provider the surface registers from above (`register_menu_facts`, `register_hidden_actions`, ...)
and `hubs` calls. Seven providers were each held by their own test, one patched reader at a time;
nothing asked whether the next provider registered would be called the same way.

This reads the class by AST: every name a `register_*` function in `hubs.py` stores a provider
under, and every call of that name in the module. Each call sits inside a `try`, or the registry is
named in `NOT_A_LINE` with the reason a failure there is the card's own. A registry that is a dict
is followed through the local it is read into (`provider = _CONFIRM_NOTES.get(path)`), and the
status provider a hub is opened with (`status_provider=`) is held the same way, since it is a
provider by argument rather than by registry.
"""
from __future__ import annotations

import ast
import unittest

from tests.support import PROJECT_ROOT

HUBS = PROJECT_ROOT / "app" / "bot" / "hubs.py"

# Registries whose call is not a line beside a card, each with why.
NOT_A_LINE = {
    "_MENU_BUILDER": "builds the menu the Menu button answers with: it is the card, not a line beside one",
    "_READ_SCOPE": "the one database session a refresh reads inside (v1.31.2); it wraps the providers rather than being one, "
                   "and with nothing registered it is a no-op",
}
# Registries that hold something other than a callable drawn onto a panel.
NOT_A_PROVIDER = {
    "_HUB_OPTION_HINTS": "strings, read and never called",
    "_PANEL_IDLE_MINUTES": "a number, read and never called",
    "_ROOT_HINT_ACTIONS": "hub actions, read and never called",
    "_HUB_OPTION_PROVIDERS": "a picker's option source: the answer to the press itself, and its own failure when it fails",
}
# A provider handed over as an argument and kept on the view.
ARGUMENT_PROVIDERS = {"status_provider"}


def registries(tree: ast.Module) -> dict[str, str]:
    """{registry name: the register_* function that fills it}."""
    found: dict[str, str] = {}
    for node in tree.body:
        if not (isinstance(node, ast.FunctionDef) and node.name.startswith("register_")):
            continue
        for inner in ast.walk(node):
            if isinstance(inner, ast.Global):
                for name in inner.names:
                    found[name] = node.name
            elif isinstance(inner, ast.Assign):
                for target in inner.targets:
                    if isinstance(target, ast.Subscript) and isinstance(target.value, ast.Name):
                        found.setdefault(target.value.id, node.name)
            elif isinstance(inner, ast.Call) and isinstance(inner.func, ast.Attribute) and inner.func.attr == "update":
                if isinstance(inner.func.value, ast.Name):
                    found.setdefault(inner.func.value.id, node.name)
    return found


def _parents(tree: ast.AST) -> dict[ast.AST, ast.AST]:
    return {child: parent for parent in ast.walk(tree) for child in ast.iter_child_nodes(parent)}


def _inside_try(node: ast.AST, parents: dict[ast.AST, ast.AST]) -> bool:
    current = node
    while current in parents:
        parent = parents[current]
        if isinstance(parent, ast.Try) and any(current is stmt for stmt in parent.body):
            return True
        if isinstance(parent, (ast.FunctionDef, ast.AsyncFunctionDef, ast.Lambda)):
            return False
        current = parent
    return False


def _function_of(node: ast.AST, parents: dict[ast.AST, ast.AST]) -> ast.AST | None:
    current = node
    while current in parents:
        current = parents[current]
        if isinstance(current, (ast.FunctionDef, ast.AsyncFunctionDef)):
            return current
    return None


def provider_calls(tree: ast.Module, names: set[str]) -> list[tuple[str, int, bool]]:
    """(registry, line, inside a try) for every call of a registered provider."""
    parents = _parents(tree)
    calls: list[tuple[str, int, bool]] = []
    # A dict registry is read into a local and the local is called.
    aliases: dict[tuple[int, str], str] = {}
    for node in ast.walk(tree):
        if not isinstance(node, ast.Assign) or len(node.targets) != 1 or not isinstance(node.targets[0], ast.Name):
            continue
        source = node.value
        registry = None
        if isinstance(source, ast.Call) and isinstance(source.func, ast.Attribute) and source.func.attr == "get" \
                and isinstance(source.func.value, ast.Name):
            registry = source.func.value.id
        elif isinstance(source, ast.Subscript) and isinstance(source.value, ast.Name):
            registry = source.value.id
        if registry in names:
            function = _function_of(node, parents)
            aliases[(id(function), node.targets[0].id)] = registry
    for node in ast.walk(tree):
        if not isinstance(node, ast.Call):
            continue
        registry = None
        func = node.func
        if isinstance(func, ast.Name):
            if func.id in names:
                registry = func.id
            else:
                registry = aliases.get((id(_function_of(node, parents)), func.id))
            if registry is None and func.id in ARGUMENT_PROVIDERS:
                registry = func.id
        elif isinstance(func, ast.Subscript) and isinstance(func.value, ast.Name) and func.value.id in names:
            registry = func.value.id
        elif isinstance(func, ast.Attribute) and func.attr in ARGUMENT_PROVIDERS:
            registry = func.attr
        if registry is not None:
            calls.append((registry, node.lineno, _inside_try(node, parents)))
    return calls


class TheReaderWorks(unittest.TestCase):
    def test_it_sees_a_bare_call_a_guarded_one_and_a_dict_registry(self):
        planted = ast.parse(
            "_LINE = None\n"
            "_NOTES = {}\n"
            "def register_line(fn):\n"
            "    global _LINE\n"
            "    _LINE = fn\n"
            "def register_note(key, fn):\n"
            "    _NOTES[key] = fn\n"
            "async def bare(i):\n"
            "    return await _LINE(i)\n"
            "async def guarded(i):\n"
            "    try:\n"
            "        return await _LINE(i)\n"
            "    except Exception:\n"
            "        return ''\n"
            "async def note(i, key):\n"
            "    provider = _NOTES.get(key)\n"
            "    return await provider(i)\n"
            "async def status(self, i):\n"
            "    return await self.status_provider(i)\n"
        )
        names = set(registries(planted))
        self.assertEqual(names, {"_LINE", "_NOTES"})
        calls = sorted(provider_calls(planted, names))
        self.assertEqual([(name, guarded) for name, _, guarded in calls],
                         [("_LINE", False), ("_LINE", True), ("_NOTES", False), ("status_provider", False)])


class EveryPanelProviderIsCalledUnderATry(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tree = ast.parse(HUBS.read_text(encoding="utf-8"), filename=str(HUBS))
        cls.registries = registries(cls.tree)
        cls.providers = set(cls.registries) - set(NOT_A_PROVIDER)
        cls.calls = provider_calls(cls.tree, cls.providers)

    def test_the_walk_sees_the_providers_the_surface_registers(self):
        for known in ("_MENU_FACTS", "_HIDDEN_ACTIONS", "_NOT_YET_UNLOCKED", "_CONFIRM_NOTES", "_MENU_SHAPE"):
            with self.subTest(registry=known):
                self.assertIn(known, self.providers, "the walk no longer sees this registry; the reader is broken, not the tree")
                self.assertTrue(any(name == known for name, _, _ in self.calls),
                                f"{known} is registered and never called in hubs.py; the reader is broken, not the tree")
        self.assertTrue(any(name == "status_provider" for name, _, _ in self.calls),
                        "the walk no longer sees the status provider being called")

    def test_every_call_of_a_provider_costs_the_line_and_not_the_card(self):
        bare = [f"hubs.py:{line}: {name}" for name, line, guarded in self.calls
                if not guarded and name not in NOT_A_LINE]
        self.assertEqual(bare, [], (
            "a registered provider is called outside a try, so one lookup that raises costs the whole "
            "panel rather than the line it draws - wrap the call and fall back to an empty line, or name "
            "the registry in NOT_A_LINE with why its failure is the card's own"))

    def test_every_registry_is_decided(self):
        """A new `register_*` either joins the walk or says why it is not a provider."""
        undecided = sorted(name for name in self.registries
                           if name not in NOT_A_PROVIDER and not any(call[0] == name for call in self.calls))
        self.assertEqual(undecided, [], (
            "these registries are filled by a register_* function and the walk found no call of them: "
            "follow how they are called, or name them in NOT_A_PROVIDER with what they hold"))

    def test_the_exemptions_are_still_true(self):
        for name in NOT_A_LINE:
            with self.subTest(registry=name):
                self.assertTrue(any(call[0] == name and not call[2] for call in self.calls),
                                f"{name} is no longer called outside a try; remove it from NOT_A_LINE")
        for name in NOT_A_PROVIDER:
            with self.subTest(registry=name):
                self.assertIn(name, self.registries, f"{name} is no longer a registry; remove it from NOT_A_PROVIDER")
