"""The bot class and the single bot instance.

Phase 8 of the main.py split (v0.19.43, docs/history/MAIN_SPLIT_PLAN.md). XianxiaBot
owns startup phases, the health and event-expiry workers, and on_message; the
instance is created here and main.py (the composition root) registers the
command surface on it. Nothing here imports main.py.
"""
from __future__ import annotations

import asyncio
import os
import time
from typing import Any

import discord
import httpx
from discord import app_commands
from discord.ext import commands

from ..database import SCHEMA_VERSION
from ..ops.config import SIMULATION_PASS_SECONDS
from ..ops.health import HealthServer, HealthState
from ..ops.http_limits import HeaderLimits
from ..ops.release_channel import announcement, api_url, newer_than_installed, newest_for_channel, parse_releases, read_release_check
from ..ai.narrator import canonical_location_reply, is_current_location_question
from ..rules.npc_memory import classify_memory, exchange_memory_summary, public_mood_hint
from ..rules.realm_hubs import city_of_place
from ..version import INSTALLED_VERSION, RELEASE_VERSION
from .admin.channel_messages import XianxiaInfoView
from .admin.release_notes import announce_release_if_new
from .admin.server_setup import dashboard_discord_control
from .admin.quest_control import dashboard_quest_control, owns as quest_control_owns
from .admin.narration_control import (
    apply_stored_chain,
    dashboard_narration_control,
    owns_narration_action,
)
from .cards import install_notices
from .channels import post_server_log
from .character_state import _remember_freeform_npc_scene
from . import maintenance, seclusion, usage
from .runtime import DB, ENGINE, SETTINGS, TYPED_PLAY_BUDGET, WORLD, _sync_realm_presence_roles, character_location_display, chunk_text, current_world_time, log, respond
from ..ai.quest_forge import store_draft
from ..rules.quests import (QUEST_DEFINITIONS, ascension_quest_seed_rows, beginner_path_seed_rows,
                            household_errand_seed_rows, profession_exam_seed_rows, realm_road_seed_rows,
                            static_quest_seed_rows)
from .services import AI_ROUTER, ALERTS, GUILD, NARRATOR, NARRATOR_CONTEXT, QUEST_FORGE, SIM
from .threads import _private_scene_for_thread
from .auction_feed import sync_lots
from .stall_feed import sync_stalls
from .war_feed import sync_wars
from .locations import _known_locations, current_npc_location
from .registry import EVENT_HANDLERS, VIEW_RESTORERS
from .typed_play import (
    Candidate, MessageInteraction, TypedPlayPicker, TypedPlayUnsupported, VERB_TABLE,
    budget_refusal, command_specs, dispatch, hint_due, hint_text, picker_prompt,
)
from .typed_play_router import (
    addressed_npc, command_named, parse_prefixed, parse_shorthand, resolve_entities,
    route_command, route_line,
)
from .ui.event_scene import spawn_system_event_thread

# The doubled-weekend announcement: the slot its "already told the server"
# marker lives in (channel_messages, a presentation table), and how often the
# worker looks. The window turns over at local midnight; a quarter hour is
# close enough for a three-day bonus and costs one engine call that reads no
# database.
WEEKEND_GIFT_KEY = "weekend_gift"
WEEKEND_GIFT_CHECK_SECONDS = 900


def weekend_announcement(window: dict[str, Any], stored: str) -> tuple[str, str | None]:
    """What to store for this weekend window, and what (if anything) to say.

    Split out of the worker so it can be tested without a Discord guild: the
    whole of the "have we already told them" decision is here, and the worker
    only does the posting.

    `window` is the engine's `support.weekend` result - the window belongs to
    the engine, and recomputing it here would be a second copy of a rule.
    `stored` is what was announced last, as "<window key>:open" or
    "<window key>:closed". Returns ("", None) when the window cannot be read.
    """
    key = str(window.get("window_key") or "")
    if not key:
        return "", None
    weekend = bool(window.get("weekend"))
    state = f"{key}:{'open' if weekend else 'closed'}"
    if stored == state:
        return state, None
    if weekend:
        closes = int(window.get("closes_unix") or 0)
        until = f" until <t:{closes}:R>" if closes else ""
        return state, (
            f"🎉 **The patron's gift is doubled{until}.**\n"
            f"Claim it with **/tribute** and take twice the usual — "
            f"every twelve hours, all weekend."
        )
    # A close is only worth saying to a server that was told it opened. Without
    # this, the first tick on a quiet Tuesday would announce the end of a
    # weekend nobody had heard about.
    if stored == f"{key}:open":
        return state, "🕯️ The weekend's doubled gift has ended. **/tribute** still pays, every twelve hours."
    return state, None


class GatedCommandTree(app_commands.CommandTree):
    """The one gate every slash command passes (v1.0.0-rc.41).

    discord.py calls `interaction_check` once per application command, before
    the handler, which is the only place in this process that sees all ~250 of
    them - including the read-only cards that never reach the engine and so
    would otherwise answer happily out of a half-migrated database.

    `serialized_user_action` was the tempting alternative and is the wrong one:
    it wraps only the ~119 state-changing handlers, so `/sheet` and `/quests`
    would have stayed open. v1.0.0-rc.56 is the proof of that, from the other
    side: the closed-door lockout lived in that decorator for twenty-six
    releases and let every read straight through, and it is the second rule
    this tree carries now.

    Named `MaintenanceAwareTree` while maintenance was the only one.
    """

    async def interaction_check(self, interaction: discord.Interaction) -> bool:
        command = getattr(interaction, "command", None)
        name = getattr(command, "qualified_name", "") or ""
        refusal = await maintenance.refuse(DB, interaction.user, command=name)
        if refusal is None:
            # The doors are shut (v1.0.0-rc.56). Here for the same reason
            # maintenance is: this is the only place in the process that sees
            # all ~250 commands, including the read-only cards that never
            # reach the engine and so would otherwise answer from behind a
            # closed door.
            refusal = await seclusion.refuse(DB, interaction.user.id, command=name)
        if refusal is None:
            # Counted only once the refusals have passed, and only for the
            # command itself: an autocomplete request shares this check and
            # is a keystroke, not a use (v1.3.5). A hub press never reaches
            # the tree, so it is counted where it lands instead.
            if interaction.type is discord.InteractionType.application_command and name:
                usage.note(DB, "/" + name)
            return True
        await respond(interaction, refusal, ephemeral=False)
        return False


class XianxiaBot(commands.Bot):
    def __init__(self) -> None:
        # Every interaction is built as a NoticeInteraction, so a plain-text
        # reply is drawn as a notice card (v1.9.0).
        install_notices()
        intents = discord.Intents.default()
        intents.guilds = True
        intents.messages = True
        intents.message_content = SETTINGS.message_content_intent
        super().__init__(
            command_prefix="!unused-",
            intents=intents,
            tree_cls=GatedCommandTree,
            # User-supplied character names/RP text must never be able to turn
            # stored/generated text into real Discord notifications.
            allowed_mentions=discord.AllowedMentions(
                everyone=False,
                roles=False,
                users=False,
                replied_user=False,
            ),
        )
        self.health_state = HealthState(supported_schema_version=SCHEMA_VERSION)
        control_token = os.getenv("BOT_CONTROL_TOKEN", "").strip() or os.getenv("DASHBOARD_TOKEN", "").strip()
        self.health_server = HealthServer(
            self.health_state,
            host=SETTINGS.health_host,
            port=SETTINGS.health_port,
            control_handler=self._dashboard_discord_control if control_token else None,
            control_token=control_token,
            header_limits=HeaderLimits(
                max_request_line_bytes=SETTINGS.http_max_request_line_bytes,
                max_header_lines=SETTINGS.http_max_header_lines,
                max_header_bytes=SETTINGS.http_max_header_bytes,
                header_deadline_seconds=SETTINGS.http_header_deadline_seconds,
                line_timeout_seconds=SETTINGS.http_header_line_timeout_seconds,
            ),
            max_connections=SETTINGS.http_max_connections,
        )
        self.operational_health_task: asyncio.Task | None = None
        self.update_check_task: asyncio.Task | None = None
        self.quest_forge_task: asyncio.Task | None = None
        self.route_audit_task: asyncio.Task | None = None
        self.weekend_gift_task: asyncio.Task | None = None
        # The emergency shutdown below schedules close() and returns, so the
        # only thing that can keep that task alive is this reference: the
        # event loop holds a weak one, and a task nothing else refers to may
        # be collected before it finishes. Deliberately NOT in the cancel list
        # in close() - it is the task running close().
        self.emergency_close_task: asyncio.Task | None = None
        self.announced_release: str | None = None
        # v1.7.3: one release check at a time when the Server Update card
        # finds the stored answer stale (read_release_check).
        self.release_check_lock = asyncio.Lock()

    async def _dashboard_discord_control(self, action: str, payload: dict[str, Any]) -> dict[str, Any]:
        # The handler is intentionally hosted by the Discord process. The GM
        # dashboard can request Discord setup work, but only discord.py owns
        # guild/channel/role mutations. Game mechanics remain in Go.
        #
        # v0.24.0: quest authoring shares this channel because the Forge is an
        # OpenRouter call and QUEST_FORGE is wired in this process. It is routed
        # to its own module rather than through dashboard_discord_control, whose
        # docstring promises it only ever touches Discord layout.
        if quest_control_owns(action):
            return await dashboard_quest_control(action, payload)
        # Routed here rather than into dashboard_discord_control for the same
        # reason quest authoring is: that function's docstring promises it only
        # ever touches Discord layout. This is a read of the router's own
        # in-process counters, so it changes nothing and audits nothing.
        if action == "ai_routing":
            # v0.31.0: beside the router's counters, the narrator's (calls
            # served procedurally by design) and the per-player budget's
            # (refusals by door), so the page shows what the milestone did.
            return {"ok": True, "action": action, "result": {
                **AI_ROUTER.health_snapshot(),
                "narrator": NARRATOR.health_snapshot(),
                "user_budget": TYPED_PLAY_BUDGET.snapshot(),
            }}
        if owns_narration_action(action):
            return await dashboard_narration_control(action, payload)
        # v1.4.0: the Server Update card asks what `check_for_release` last
        # found, so release_channel.py stays the one comparison. v1.7.3: an
        # answer older than RELEASE_CARD_MAX_AGE_SECONDS is refreshed first -
        # the daily worker alone left the card naming v1.7.1 for a day after
        # v1.7.2 was published. At most one GitHub call per fifteen minutes,
        # however often the card is loaded.
        if action == "release":
            return {"ok": True, "action": action, "result": await read_release_check(
                lambda: self.health_state.checks.get("release_channel"),
                self.check_for_release, self.release_check_lock, time.time,
                enabled=SETTINGS.update_check_enabled,
            )}
        return await dashboard_discord_control(self, action, payload)

    async def _mark_startup_phase(self, phase: str, detail: dict | None = None) -> None:
        first_ready = self.health_state.mark_phase(phase, detail=detail or {})
        if first_ready:
            try:
                await DB.record_startup_event(
                    self.health_state.boot_id, phase, status="ready", detail=detail or {}
                )
            except Exception:
                # Health-state persistence must never invalidate an otherwise
                # healthy startup after the database itself has been verified.
                log.exception("Could not persist startup phase %s", phase)

    async def setup_hook(self) -> None:
        # Persistent read-only guide controls survive process/container restarts.
        self.add_view(XianxiaInfoView())
        log.info("XIANXIA_STARTUP version=%s schema_version=%s", RELEASE_VERSION, SCHEMA_VERSION)
        phase = "HEALTH_SERVER"
        try:
            await self.health_server.start()

            phase = "DATABASE_READY"
            await DB.init()
            schema = await DB.get_schema_status()
            if not schema.get("compatible"):
                raise RuntimeError(
                    f"Schema mismatch: current={schema.get('current')} supported={schema.get('supported')}"
                )
            self.health_state.set_schema_version(int(schema["current"]))
            db_probe = await DB.operational_health()
            self.health_state.set_check("database", bool(db_probe.get("ok")), **{k: v for k, v in db_probe.items() if k != "ok"})
            await self._mark_startup_phase(
                "DATABASE_READY",
                {
                    "release_version": RELEASE_VERSION,
                    "schema_version": int(schema["current"]),
                    "migrations": int(schema["migrations"]),
                    "journal_mode": db_probe.get("journal_mode", "unknown"),
                },
            )

            phase = "CATALOG_READY"
            await DB.seed_world_territories(WORLD.data)
            # The engine fills content_* from the file (schema 51); asking
            # before the counts below are read is what makes CATALOG_READY
            # report the tables the readers actually use.
            content_sync = await DB.sync_content()
            await DB.sync_rag_canon(WORLD.data)
            # v0.22.0: the authored commission pool. Insert-only, so a GM's
            # edits and retirements survive every restart.
            #
            # v0.23.1: the static quests are seeded through the same path. They
            # carry no giver, so they stay ordinary quests - the row exists so
            # the engine can tell `first_steps` from a key nobody defined.
            #
            # v1.0.0-rc.26: the beginner path comes through here too, and it is
            # the reason the seeding has to happen before anybody can be made:
            # `character.create` hands the first stage over in the transaction
            # that makes the character, and a definition that is not here yet
            # costs that player their quest. It cannot cost them the character
            # - the engine treats a missing definition as "no quest" rather
            # than as an error - but the window should not exist at all.
            seeded_commissions = await DB.sync_commission_pool(
                list(WORLD.data.get("commissions") or [])
                + static_quest_seed_rows(QUEST_DEFINITIONS)
                + beginner_path_seed_rows(WORLD)
                + realm_road_seed_rows(WORLD)
                + household_errand_seed_rows(WORLD)
                + ascension_quest_seed_rows(WORLD)
                + profession_exam_seed_rows(WORLD)
            )
            catalog_counts = await DB.catalog_counts()
            rag_counts = await DB.rag_stats()
            await self._mark_startup_phase("CATALOG_READY", {**catalog_counts, "commissions_seeded": seeded_commissions,
                                                             "content_hash": str(content_sync.get("hash") or "")[:12],
                                                             "content_applied": bool(content_sync.get("applied")),
                                                             **{f"rag_{k}": v for k, v in rag_counts.items()}})

            phase = "SIMULATION_READY"
            wt_state = await ENGINE.world_clock()
            await SIM.initialize(int(wt_state["game_minute"]))
            await self._mark_startup_phase(
                "SIMULATION_READY", {"game_minute": int(wt_state["game_minute"])}
            )

            # Every panel that outlives a process gets registered again
            # (v1.0.0-rc.22). Discord kept the messages across the restart; the
            # views did not, so without this every live event scene and every
            # interrupted exploration came back with dead controls. The
            # registry is what makes this "all of them" rather than "the one
            # somebody remembered" - each family registers its own restorer,
            # and restore_all never raises.
            phase = "PANELS_RESTORED"
            restored = await VIEW_RESTORERS.restore_all(self)
            log.info("PANELS_RESTORED %s", " ".join(f"{k}={v}" for k, v in sorted(restored.items())) or "none")

            phase = "COMMAND_SYNC"
            synced = await self.tree.sync(guild=GUILD)
            log.info("COMMANDS_READY count=%s guild=%s", len(synced), SETTINGS.guild_id)
            # The GM's dashboard-chosen chain, if there is one, before any
            # narration goes out: the .env values are the baseline, not the
            # last word. A failure here must never block startup - narration
            # falls back to .env and then to procedural prose either way.
            try:
                applied = await apply_stored_chain()
                if applied.get("applied"):
                    log.info("AI_CHAIN_RESTORED %s", applied.get("slots"))
            except Exception:
                log.exception("Could not apply the stored narration chain")
            self.event_expiry_task = asyncio.create_task(self.event_expiry_worker())
            self.operational_health_task = asyncio.create_task(self.operational_health_worker())
            if SETTINGS.update_check_enabled:
                self.update_check_task = asyncio.create_task(self.update_check_worker())
            if SETTINGS.quest_forge_auto:
                self.quest_forge_task = asyncio.create_task(self.quest_forge_worker())
            if SETTINGS.route_audit_hours:
                self.route_audit_task = asyncio.create_task(self.route_audit_worker())
            # No longer gated on a listing being configured: the tribute is the
            # server's own and always exists, so its doubled weekend always
            # has something to announce.
            self.weekend_gift_task = asyncio.create_task(self.weekend_gift_worker())
        except Exception as exc:
            self.health_state.fail(phase, exc)
            failure_detail = {
                "phase": phase,
                "boot_id": self.health_state.boot_id,
                "type": type(exc).__name__,
                "message": str(exc),
            }
            delivered = await ALERTS.send(
                "startup_failed",
                f"Bot startup failed during {phase}: {exc}",
                severity="critical",
                details=failure_detail,
            )
            if self.health_state.phases["DATABASE_READY"].ready:
                try:
                    await DB.record_startup_event(
                        self.health_state.boot_id, phase, status="failed", detail=failure_detail,
                    )
                    await DB.record_operational_alert(
                        "startup_failed", severity="critical",
                        message=f"Bot startup failed during {phase}: {exc}",
                        detail=failure_detail, delivered=delivered,
                    )
                except Exception:
                    log.exception("Could not persist startup failure")
            raise

    async def operational_health_worker(self) -> None:
        # The exception boundary is per-iteration (like event_expiry_worker),
        # not around the whole loop: a single transient failure from
        # DB.operational_health()/flush_slow_query_log()/observability_snapshot()
        # or alert persistence used to land in an outer `except Exception` that
        # then let the coroutine return - silently disabling operational
        # monitoring for the rest of the process's life. Catching per iteration
        # means a transient SQLite/IO hiccup logs, alerts once, and the worker
        # tries again on the next tick instead of dying for good.
        try:
            while not self.is_closed():
                try:
                    probe = await DB.operational_health()
                    self.health_state.set_check(
                        "database", bool(probe.get("ok")),
                        **{k: v for k, v in probe.items() if k != "ok"},
                    )
                    flushed = await DB.flush_slow_query_log()
                    obs = await DB.observability_snapshot()
                    for key in (
                        "query_count", "slow_query_count", "recent_slow_queries_1h", "max_query_latency_ms",
                        "connections_opened", "connections_reused", "writer_wait_count", "writer_wait_ms",
                        "catalog_cache_entries", "catalog_cache_hits", "catalog_cache_misses",
                    ):
                        self.health_state.set_metric(key, float(obs.get(key, 0)))
                    try:
                        engine_status = await ENGINE.database_status()
                        self.health_state.set_check("game_engine", True, **engine_status)
                        self.health_state.set_metric("go_engine_requests", float(engine_status.get("requests", 0)))
                    except Exception as exc:
                        self.health_state.set_check("game_engine", False, error=str(exc))
                    if not probe.get("ok"):
                        detail = {k: v for k, v in probe.items() if k != "ok"}
                        delivered = await ALERTS.send("database_degraded", "SQLite operational health probe failed", severity="critical", details=detail)
                        if probe.get("schema_intact") is False:
                            # The most common cause is an operator removing the
                            # SQLite file while this process is still alive.  Stop
                            # cleanly so Docker's restart policy runs DB.init()
                            # before Discord commands can touch the replacement.
                            log.critical(
                                "DATABASE_SCHEMA_LOST missing_tables=%s; closing for automatic recovery",
                                ",".join(str(name) for name in probe.get("missing_tables", [])),
                            )
                            self.health_state.clear_phase(
                                "DATABASE_READY", reason="required SQLite tables disappeared"
                            )
                            # Held on self, not fire-and-forget: this worker
                            # returns on the next line and a task with no
                            # strong reference can be garbage-collected
                            # mid-flight - which would leave the process up on
                            # a database it has just declared lost, the one
                            # outcome this branch exists to prevent.
                            self.emergency_close_task = asyncio.create_task(self.close())
                            return
                        await DB.record_operational_alert("database_degraded", severity="critical", message="SQLite operational health probe failed", detail=detail, delivered=delivered)
                    if int(obs.get("recent_slow_queries_1h", 0)) >= 5:
                        detail = {"recent_slow_queries_1h": obs.get("recent_slow_queries_1h"), "max_query_latency_ms": obs.get("max_query_latency_ms"), "threshold_ms": obs.get("slow_query_threshold_ms"), "flushed": flushed}
                        delivered = await ALERTS.send("slow_query_pressure", "Slow-query pressure exceeded the operational threshold", severity="warning", details=detail)
                        await DB.record_operational_alert("slow_query_pressure", severity="warning", message="Slow-query pressure exceeded the operational threshold", detail=detail, delivered=delivered)
                except asyncio.CancelledError:
                    raise
                except Exception as exc:
                    log.exception("Operational health worker iteration failed")
                    self.health_state.set_check("database", False, error="health worker failed")
                    delivered = await ALERTS.send("health_worker_failed", str(exc), severity="critical")
                    try:
                        await DB.record_operational_alert("health_worker_failed", severity="critical", message=str(exc), delivered=delivered)
                    except Exception:
                        log.exception("Could not persist health-worker alert")
                await asyncio.sleep(30)
        except asyncio.CancelledError:
            pass

    async def check_for_release(self) -> str | None:
        """One release-channel check. Returns the announcement text when a
        newer release exists on the configured channel (and posts it to the
        log channel the first time per process), else None. Never raises:
        the channel being unreachable is a health check, not a bot failure."""
        channel = SETTINGS.update_channel
        try:
            async with httpx.AsyncClient(timeout=httpx.Timeout(15.0), headers={
                "Accept": "application/vnd.github+json",
                "User-Agent": f"xianxia-rp-bot/{RELEASE_VERSION}",
            }) as client:
                response = await client.get(api_url(SETTINGS.update_repository))
                response.raise_for_status()
                releases = parse_releases(response.text)
        except Exception as exc:
            self.health_state.set_check("release_channel", False, channel=channel, error=f"{type(exc).__name__}: {exc}"[:200])
            return None
        newest = newest_for_channel(releases, channel)
        available = newer_than_installed(newest, INSTALLED_VERSION)
        self.health_state.set_check(
            "release_channel", True, channel=channel, installed=INSTALLED_VERSION,
            newest=newest.version_text if newest else None,
            update_available=bool(available),
        )
        if available is None:
            return None
        text = announcement(available, INSTALLED_VERSION, channel)
        if self.announced_release != available.version_text:
            self.announced_release = available.version_text
            await post_server_log(self.get_guild(SETTINGS.guild_id), "Update available", text)
        return text

    async def forge_quests_from_history(self, *, limit: int = 3) -> list[dict[str, Any]]:
        """Draft a quest for each notable world-history event that has none
        yet. Idempotent: a drafted event is remembered by its source_key
        (`history:<id>`), whatever became of the draft. Returns the new rows."""
        threshold = int(SETTINGS.quest_forge_min_significance)
        events = await DB.list_world_history(limit=60)
        seen = {str(row.get("source_key")) for row in await DB.list_quest_definitions()}
        created: list[dict[str, Any]] = []
        for event in events:
            if len(created) >= limit:
                break
            if str(event.get("visibility") or "public") != "public" or int(event.get("significance") or 0) < threshold:
                continue
            source_key = f"history:{event.get('history_id')}"
            if source_key in seen:
                continue
            story = f"{event.get('title', '')}. {event.get('summary', '')} (at {event.get('location') or 'an unknown place'})"
            result = await QUEST_FORGE.draft(story, source_key=source_key, fallback_event=event)
            if result.definition is None:
                log.warning("Quest Forge could not draft for history %s: %s", source_key, "; ".join(result.errors[:3]))
                continue
            row = await store_draft(DB, result, story=story, origin="world_history", created_by=0)
            created.append(row)
            seen.add(source_key)
        if created:
            titles = "\n".join(f"• {row['title']} (`{row['quest_key']}`)" for row in created)
            await post_server_log(
                self.get_guild(SETTINGS.guild_id), "Quest drafts ready",
                f"The Forge drafted {len(created)} quest(s) from recent world history. Review with **/admin → World → Quests**.\n{titles}",
            )
        return created

    async def quest_forge_worker(self) -> None:
        # Opt-in (QUEST_FORGE_AUTO). Same shape as the other workers: first
        # pass a few minutes after startup, then every QUEST_FORGE_INTERVAL_HOURS.
        try:
            await asyncio.sleep(180)
            while not self.is_closed():
                try:
                    await self.forge_quests_from_history()
                except asyncio.CancelledError:
                    raise
                except Exception:
                    log.exception("Quest Forge iteration failed")
                await asyncio.sleep(SETTINGS.quest_forge_interval_hours * 3600)
        except asyncio.CancelledError:
            pass

    async def announce_weekend_gift(self) -> None:
        """Post once when the doubled weekend opens, and once when it closes.

        The window itself is the engine's (`support.weekend`): a weekend
        computed here as well would be a second copy of a rule, and two copies
        are how a bonus comes to be announced at one hour and paid from
        another. The decision of whether the server has already been told is
        `weekend_announcement` above; this only posts and remembers.

        The marker is the window key in `channel_messages`, a presentation
        table Python owns, so a restart mid-weekend re-reads what was
        announced rather than announcing it again.
        """
        guild = self.get_guild(SETTINGS.guild_id)
        if guild is None:
            return
        window = dict(await ENGINE.action("support.weekend", 0, {}) or {})
        stored_messages = await DB.get_channel_messages(guild.id)
        stored = str((stored_messages.get(WEEKEND_GIFT_KEY) or {}).get("content") or "")
        state, text = weekend_announcement(window, stored)
        if not state or state == stored:
            return
        message_id: int | None = None
        if text:
            channel_id = (await DB.get_server_config(guild.id)).get("announcement_channel_id")
            channel = guild.get_channel(int(channel_id)) if channel_id else None
            if isinstance(channel, discord.TextChannel):
                try:
                    message_id = (await channel.send(text)).id
                except (discord.Forbidden, discord.HTTPException):
                    # Deliberately not stored: an unsent announcement is
                    # retried on the next tick, not marked as delivered.
                    log.exception("Could not announce the weekend gift")
                    return
        await DB.set_channel_message(guild.id, WEEKEND_GIFT_KEY, content=state, message_id=message_id)

    async def weekend_gift_worker(self) -> None:
        # Same per-iteration exception boundary as the workers above. The
        # window turns over at local midnight, so a quarter-hour tick puts the
        # announcement within fifteen minutes of it - close enough for a bonus
        # that runs three days, and cheap: the engine query reads no database.
        await self.wait_until_ready()
        try:
            await asyncio.sleep(45)
            while not self.is_closed():
                try:
                    await self.announce_weekend_gift()
                except asyncio.CancelledError:
                    raise
                except Exception:
                    log.exception("Weekend gift announcement iteration failed")
                await asyncio.sleep(WEEKEND_GIFT_CHECK_SECONDS)
        except asyncio.CancelledError:
            pass

    async def update_check_worker(self) -> None:
        # Same per-iteration exception boundary as operational_health_worker.
        # First check a minute after the command sync, then every
        # UPDATE_CHECK_HOURS; a newer release is announced once per process.
        try:
            await asyncio.sleep(60)
            while not self.is_closed():
                try:
                    await self.check_for_release()
                except asyncio.CancelledError:
                    raise
                except Exception:
                    log.exception("Update check iteration failed")
                await asyncio.sleep(SETTINGS.update_check_hours * 3600)
        except asyncio.CancelledError:
            pass

    async def route_audit_worker(self) -> None:
        # Same per-iteration exception boundary as the workers above. The first
        # pass waits for the rate limiter to have a settled view of the day's
        # budget rather than probing into a cold start.
        try:
            await asyncio.sleep(120)
            while not self.is_closed():
                try:
                    await AI_ROUTER.audit_routes()
                except asyncio.CancelledError:
                    raise
                except Exception:
                    log.exception("Route audit iteration failed")
                await asyncio.sleep(SETTINGS.route_audit_hours * 3600)
        except asyncio.CancelledError:
            pass

    async def close_event_scene(self, record: dict, *, manual: bool = False) -> None:
        guild = self.get_guild(SETTINGS.guild_id)
        if guild is None:
            return

        thread: discord.Thread | None = guild.get_thread(int(record["thread_id"]))
        if thread is None:
            try:
                fetched = await guild.fetch_channel(int(record["thread_id"]))
                if isinstance(fetched, discord.Thread):
                    thread = fetched
            except (discord.Forbidden, discord.NotFound, discord.HTTPException):
                thread = None

        closing = (
            "🌀 **The secret realm is closing.** Spatial cracks seal one after another, and all remaining "
            "cultivators are expelled before the entrance vanishes."
            if record.get("event_type") == "secret_realm"
            else "🔒 **This event has ended.** The scene is now closed."
        )
        if manual:
            closing += "\n*Closed early by an administrator.*"

        if thread is not None:
            try:
                if thread.archived:
                    await thread.edit(archived=False, reason="Post Xianxia event closing message")
                await thread.send(closing)
            except (discord.Forbidden, discord.HTTPException):
                log.exception("Could not post closing message in thread %s", record["thread_id"])
            try:
                await thread.edit(locked=True, archived=True, reason="Xianxia event expired")
            except discord.Forbidden:
                # Locking requires Manage Threads. Archiving may still be allowed for a bot-owned thread.
                try:
                    await thread.edit(archived=True, reason="Xianxia event expired")
                except (discord.Forbidden, discord.HTTPException):
                    log.exception("Could not archive event thread %s", record["thread_id"])
            except discord.HTTPException:
                log.exception("Could not close event thread %s", record["thread_id"])

        event_key = record.get("event_key")
        if event_key:
            try:
                wt = await current_world_time()
                await DB.finalize_world_event_history(str(event_key), game_minute=wt.total_minutes)
            except Exception:
                log.exception("Could not finalize event participation history for %s", event_key)
        await DB.close_event_thread(int(record["thread_id"]), event_key)

        announcement_channel_id = record.get("announcement_channel_id")
        if announcement_channel_id:
            channel = guild.get_channel(int(announcement_channel_id))
            if isinstance(channel, discord.TextChannel):
                try:
                    label = "Secret realm" if record.get("event_type") == "secret_realm" else "World event"
                    await channel.send(f"🔒 **{label} closed — {record['title']}**")
                except (discord.Forbidden, discord.HTTPException):
                    pass

    async def open_engine_event_scene(self, event: dict[str, Any]) -> None:
        """Open the scene for one event the tick spawned (the one door for it).

        The run's own event carries the impacts and the site count; a sweep
        rebuilds the event from its row and has only what the row keeps.
        """
        guild = self.get_guild(SETTINGS.guild_id)
        if not guild:
            return
        impacts = [str(x) for x in list(event.get("impacts") or [])]
        consequence = str(event.get("consequence_text") or "").strip()
        # How much is actually in the scene, so the call to arms says what is
        # waiting rather than only that something happened.
        site_nodes = int(event.get("site_nodes") or 0)
        # The type the engine gave the row rides through rather than being
        # flattened to "random_event" here (v1.0.0-rc.22): a realm on rotation is
        # a secret_realm, which is what closes it under its own label and draws
        # it the realm's own panel.
        event_type = str(event.get("event_type") or "random_event")
        title = str(event.get("title") or "World Event")
        headline = (
            f"🌀 **SECRET REALM OPENS — {title}**" if event_type == "secret_realm"
            else f"⚡ **AUTONOMOUS WORLD EVENT — {title}**"
        )
        await spawn_system_event_thread(
            guild, title=title, event_type=event_type,
            event_key=str(event.get("event_key") or ""), expires_at=float(event.get("expires_at") or time.time() + 7200),
            announcement=(
                f"{headline}\n📍 **{event.get('location','Unknown')}**\n{event.get('description','')}"
                + (f"\n\n**Persistent consequence:** {consequence}" if consequence else "")
                + (f"\n**Systems changed:** {'; '.join(impacts)}" if impacts else "")
                + (f"\n**On site:** {site_nodes} things to fight, harvest or handle." if site_nodes else "")
            ),
        )

    async def sweep_events_without_a_scene(self) -> None:
        """Give every active tick-spawned event a thread, whatever lost it (v1.34.0).

        The scene is opened from the run the tick hands back; a tick that failed
        after committing the event, or a restart between the two, left an active
        event nobody could walk into until it expired. This is the second door
        to the same scene, and `open_engine_event_scene` is still the only one
        that builds it. A row is retried no more than every five minutes, so a
        guild with no scene channel is not hammered every cycle.
        """
        now = time.time()
        tried = self.__dict__.setdefault("_scene_sweep_tried", {})
        for key in [k for k, at in tried.items() if now - at > 3600]:
            del tried[key]
        # A spawn that is still in flight registers within seconds.
        for row in await DB.get_active_events_without_a_scene(started_before=now - 60):
            key = str(row["event_key"])
            if now - tried.get(key, 0.0) < 300:
                continue
            tried[key] = now
            payload = dict(row.get("payload") or {})
            log.warning("Active event %s has no thread; opening its scene", key)
            try:
                await self.open_engine_event_scene({
                    "event_key": key, "event_type": row.get("event_type"), "title": row.get("title"),
                    "location": row.get("location"), "expires_at": row.get("ends_at"),
                    "description": payload.get("description") or "",
                    "consequence_text": payload.get("consequence_text") or "",
                })
            except Exception:
                log.exception("Could not open the missing scene for event %s", key)

    async def event_expiry_worker(self) -> None:
        await self.wait_until_ready()
        try:
            while not self.is_closed():
                try:
                    automation = await DB.get_automation_settings()
                    if automation.get("event_expiry", True):
                        for record in await DB.get_expired_event_threads():
                            await self.close_event_scene(record)
                    wt = await current_world_time()
                    # Autonomous world-event selection, activation, RNG and persistent consequences are Go-owned.
                    simulation_runs = await SIM.run_due(automation)
                    # The tick is what settles auctions (finalizeAuctions in
                    # Go); the live cards follow it here, every cycle, so a
                    # struck lot reads as struck within a tick of the gavel.
                    try:
                        await sync_lots(self.get_guild(SETTINGS.guild_id))
                    except Exception:
                        log.exception("Could not settle live auction cards")
                    # The town buys from stalls inside the tick (npc_stalls.go)
                    # and tells Python only a count, so the stall cards follow
                    # the tick the same way (v1.7.0).
                    try:
                        await sync_stalls(self.get_guild(SETTINGS.guild_id))
                    except Exception:
                        log.exception("Could not refresh the stall cards")
                    # The world's own sieges are fought, and its wars declared,
                    # inside the tick too; the war fronts follow it (v1.24.0).
                    try:
                        await sync_wars(self.get_guild(SETTINGS.guild_id), game_minute=wt.total_minutes)
                    except Exception:
                        log.exception("Could not refresh the war cards")
                    for sim_run in simulation_runs:
                        log.info("World simulation %s: %s", sim_run.system, sim_run.summary)
                        for event in sim_run.events:
                            await self.open_engine_event_scene(event)
                    if automation.get("maintenance_cleanup", True) and int(time.time()) % 3600 < 30:
                        await DB.maintenance_cleanup(wt.total_minutes)
                except Exception:
                    log.exception("Event expiry worker failed")
                # Outside the tick's own try: a tick that failed outright is
                # exactly when a committed event is left without its scene.
                try:
                    await self.sweep_events_without_a_scene()
                except Exception:
                    log.exception("Could not sweep the events without a scene")
                await asyncio.sleep(SIMULATION_PASS_SECONDS)
        except asyncio.CancelledError:
            pass

    async def close(self) -> None:
        for task_name in ("event_expiry_task", "operational_health_task", "update_check_task", "quest_forge_task", "route_audit_task", "weekend_gift_task"):
            task = getattr(self, task_name, None)
            if task:
                task.cancel()
        self.health_state.clear_phase("DISCORD_READY", reason="shutdown")
        self.health_state.set_check("discord_gateway", False, reason="shutdown")
        await self.health_server.stop()
        await super().close()

    async def on_ready(self) -> None:
        detail = {
            "user": str(self.user),
            "user_id": getattr(self.user, "id", None),
            "guild_id": SETTINGS.guild_id,
            "narrator": NARRATOR.provider_label if NARRATOR.enabled else "disabled",
        }
        await self._mark_startup_phase("DISCORD_READY", detail)
        self.health_state.set_check("discord_gateway", True, guild_id=SETTINGS.guild_id)
        log.info(
            "Logged in as %s (%s). Narrator: %s",
            self.user,
            getattr(self.user, "id", "?"),
            NARRATOR.provider_label if NARRATOR.enabled else "disabled",
        )
        await self._announce_release()

    async def _announce_release(self) -> None:
        """Post this release's notes in #updates, once per guild per release.

        Here rather than in `setup_hook` because it needs the guild objects,
        and after DISCORD_READY because nothing about it is load-bearing: a
        failure must not keep the bot from coming up, which is why the whole
        thing is inside one try.
        """
        for guild in list(self.guilds):
            try:
                announced = await announce_release_if_new(guild)
            except Exception:
                log.exception("Release announcement failed for guild %s", guild.id)
                continue
            if announced:
                log.info("Announced release %s in guild %s", announced, guild.id)

    async def on_disconnect(self) -> None:
        self.health_state.clear_phase("DISCORD_READY", reason="gateway disconnected")
        self.health_state.set_check("discord_gateway", False, reason="gateway disconnected")
        log.warning("DISCORD_NOT_READY reason=gateway_disconnected boot_id=%s", self.health_state.boot_id)

    async def on_resumed(self) -> None:
        detail = {
            "user": str(self.user),
            "user_id": getattr(self.user, "id", None),
            "guild_id": SETTINGS.guild_id,
            "resumed": True,
        }
        await self._mark_startup_phase("DISCORD_READY", detail)
        self.health_state.set_check("discord_gateway", True, guild_id=SETTINGS.guild_id, resumed=True)

    async def on_message(self, message: discord.Message) -> None:
        """Typed play (v0.21.1).

        In the channels AUTO_NARRATE listens to, a line is one of three things:

        * ``> action`` - the typed-play prefix. The router turns it into the
          same handler a hub button would run; the engine resolves it; the
          narration is whatever that action already produces.
        * dialogue - un-prefixed, but it addresses an NPC who is present, or
          @mentions the bot. ``/talk`` for the former, free narration for the
          latter (a mention is an explicit "narrator, react").
        * speech - everything else. Recorded in history, no reply, no model
          call. This is most lines in a roleplay channel.

        Every line that can reach the engine or the narrator first spends a
        token from the per-player budget; speech is free. Before v0.21.1 every
        line in these channels was a narration call that decided nothing.
        """
        if message.author.bot or not message.guild:
            return
        if message.guild.id != SETTINGS.guild_id:
            return
        if not SETTINGS.message_content_intent:
            return

        # The shorthand is heard in every channel of the guild, not only the
        # ones AUTO_NARRATE listens to, so it is read before the gate below.
        # Both steps are pure - a slice and a dictionary lookup - so a line
        # that is not one, or that names no command, costs nothing at all.
        shorthand = parse_shorthand(message.content, SETTINGS.typed_play_shorthand)
        named = command_named(shorthand, commands=command_specs()) if shorthand is not None else None
        mentioned = self.user is not None and self.user in message.mentions

        # The world is closed (v1.0.0-rc.41). This covers the two doors that
        # never touch the command tree - a typed line and the shorthand heard
        # in every channel - and it is placed after the cheap parse so an
        # ordinary sentence in an ordinary channel still costs nothing, and
        # before every database read below so a closed world is not answering
        # queries it is in the middle of migrating.
        addressing_the_game = (
            shorthand is not None
            or mentioned
            or parse_prefixed(message.content, SETTINGS.typed_play_prefix) is not None
        )
        if addressing_the_game:
            closed = await maintenance.refuse(DB, message.author)
            if closed is None:
                closed = await seclusion.refuse(DB, message.author.id)
            if closed is not None:
                await message.reply(closed, mention_author=False)
                return
        parent_id = message.channel.parent_id if isinstance(message.channel, discord.Thread) else None
        hub_record = await DB.get_realm_hub_by_channel(message.guild.id, int(parent_id or message.channel.id))
        character = await DB.get_character(message.author.id)
        private_scene = None
        if character and isinstance(message.channel, discord.Thread):
            private_scene = await _private_scene_for_thread(
                message.guild, message.channel.id, message.author.id, character
            )
        auto_channel = (
            SETTINGS.auto_narrate
            and (
                bool(hub_record)
                or bool(private_scene)
                or (bool(SETTINGS.rp_channel_ids) and (message.channel.id in SETTINGS.rp_channel_ids or parent_id in SETTINGS.rp_channel_ids))
            )
        )
        active_event_thread = (
            SETTINGS.auto_narrate_event_threads
            and isinstance(message.channel, discord.Thread)
            and await DB.is_active_event_thread(message.channel.id)
        )
        # A shorthand line that named a command is heard wherever it was typed;
        # one that named none is only heard where typed play already listens,
        # so "x marks the spot" in a chat channel stops here, silently.
        if not mentioned and not auto_channel and not active_event_thread and named is None:
            return

        content = message.content
        if self.user:
            content = content.replace(f"<@{self.user.id}>", "").replace(f"<@!{self.user.id}>", "").strip()
        if not content:
            return
        typed = parse_prefixed(content, SETTINGS.typed_play_prefix)

        if not character:
            # Speech from someone without a cultivator is just chat. Only an
            # attempt to act, or a direct mention, earns the onboarding nudge.
            if typed is not None or mentioned or shorthand is not None:
                await message.reply("Create your cultivator first with **/begin**.")
            return
        if isinstance(message.channel, discord.Thread) and parent_id:
            cfg = await DB.get_server_config(message.guild.id)
            if int(parent_id) == int(cfg.get("exploration_channel_id") or 0) and not private_scene:
                if typed is not None or mentioned or shorthand is not None:
                    await message.reply("This is not your active private expedition thread.")
                return
        # Capitals are visible only while you stand in them (v0.21.6); a road
        # journey settles in the engine, so keep the presence role honest on
        # every line here too. No API call when nothing changed.
        try:
            await _sync_realm_presence_roles(message.guild, message.author, character)
        except Exception:
            log.exception("Realm presence role synchronization failed")
        # A capital's gate, district, shop or auction hall is that capital
        # (v1.0.9): the presence role above resolves the city and lets the
        # cultivator see this channel, so the line they type here asks the
        # same question. It compared the raw place until v1.41 and refused
        # somebody standing at the capital's South Gate in its own channel.
        if hub_record and city_of_place(character.get("location", ""), WORLD.locations) != str(hub_record.get("location", "")):
            if typed is not None or mentioned or shorthand is not None:
                await message.reply(
                    f"🏙️ This channel represents **{hub_record['location']}** in **{hub_record['world_name']}**. "
                    f"Your cultivator is currently at **{await character_location_display(character)}**. "
                    "Use **/travel → Realm Capitals → Go** before roleplaying here."
                )
            return

        epic = bool(active_event_thread)

        async def narrate(via: Any) -> None:
            await self.narrate_freeform(
                message=message, character=character, content=content,
                private_scene=private_scene, epic=epic, via=via,
            )

        # --- shorthand: "x explore" names a command, in any channel -----------
        # The prefix wins if a line somehow reads as both. A line that names no
        # command is only routed where typed play already listens; anywhere else
        # it is speech and this returns having spent nothing, which is what lets
        # the shorthand be heard guild-wide without "x marks the spot" in a
        # chat channel drawing a picker.
        if shorthand is not None and typed is None:
            listening = bool(mentioned or auto_channel or active_event_thread)
            if named is None and not listening:
                return
            refusal = budget_refusal(message.author.id, door="shorthand")
            if refusal:
                await message.reply(refusal, mention_author=False, delete_after=20)
                return
            present = await EVENT_HANDLERS.invoke("scene_action_targets", character)
            known = await _known_locations(message.author.id, character)
            inventory = await DB.get_inventory(message.author.id)
            carried = [(item_id, WORLD.item_name(item_id)) for item_id, quantity in dict(inventory or {}).items() if int(quantity or 0) > 0]
            if named is not None:
                route = route_command(shorthand, match=named, table=VERB_TABLE, present=present,
                                      locations=sorted(known), items=carried)
            else:
                route = route_line(shorthand, table=VERB_TABLE, present=present, all_npcs=WORLD.npcs,
                                   locations=sorted(known), items=carried)
            if route.kind == "refusal":
                await message.reply(route.message, mention_author=False, delete_after=30)
                return
            if route.kind == "dispatch" and route.single is not None:
                await self._dispatch_typed(message, route.single)
                return
            # Only the verb-table fallback can be ambiguous, and that runs only
            # where typed play already listens, so the picker never appears in
            # an ordinary chat channel.
            view = TypedPlayPicker(owner_id=message.author.id, route=route, narrate=narrate)
            try:
                view.message = await message.reply(picker_prompt(route), view=view, mention_author=False)
            except discord.HTTPException:
                log.exception("Typed play could not post its shorthand picker")
            return

        # --- un-prefixed: speech, unless it addresses someone -----------------
        if typed is None:
            npc = None if mentioned else await self._addressed_present_npc(content, character)
            if npc is None:
                # Speech is history. (A line that dispatches to a handler is
                # not recorded here: /talk records it as "To Qiao: ...", the
                # scene action records its own line - so the narrator's
                # context never sees the same line twice.)
                await DB.add_history(
                    message.channel.id,
                    user_id=message.author.id,
                    speaker=character["name"],
                    content=content,
                )
            if is_current_location_question(content):
                narration = canonical_location_reply(character)
                await DB.add_history(
                    message.channel.id,
                    user_id=None,
                    speaker="World",
                    content=narration,
                )
                await message.reply(narration, mention_author=False)
                return
            if mentioned:
                refusal = budget_refusal(message.author.id)
                if refusal:
                    await message.reply(refusal, mention_author=False, delete_after=20)
                    return
                await narrate(None)
                return
            if npc is not None:
                refusal = budget_refusal(message.author.id)
                if refusal:
                    await message.reply(refusal, mention_author=False, delete_after=20)
                    return
                candidate = Candidate("talk", f"Talk to {npc}", {"npc": npc, "message": content})
                await self._dispatch_typed(message, candidate)
                return
            # Speech. Recorded above; nothing else happens. Once a day, if it
            # looked like an action, say how to make it one.
            if SETTINGS.typed_play_hint and VERB_TABLE.looks_like_action(content) and hint_due(message.author.id):
                try:
                    await message.reply(hint_text(), mention_author=False, delete_after=45)
                except discord.HTTPException:
                    pass
            return

        # --- prefixed: an action to resolve ----------------------------------
        refusal = budget_refusal(message.author.id)
        if refusal:
            await message.reply(refusal, mention_author=False, delete_after=20)
            return
        present = await EVENT_HANDLERS.invoke("scene_action_targets", character)
        # What a root with an argument is resolved against (v0.33.0): the
        # places this player knows and the things they carry. Two reads, only
        # on a prefixed line that has already spent its token.
        known = await _known_locations(message.author.id, character)
        inventory = await DB.get_inventory(message.author.id)
        carried = [(item_id, WORLD.item_name(item_id)) for item_id, quantity in dict(inventory or {}).items() if int(quantity or 0) > 0]
        route = route_line(typed, table=VERB_TABLE, present=present, all_npcs=WORLD.npcs, locations=sorted(known), items=carried)
        if route.kind == "refusal":
            await message.reply(route.message, mention_author=False)
            return
        if route.kind == "dispatch" and route.single is not None:
            await self._dispatch_typed(message, route.single)
            return
        view = TypedPlayPicker(owner_id=message.author.id, route=route, narrate=narrate)
        try:
            view.message = await message.reply(picker_prompt(route), view=view, mention_author=False)
        except discord.HTTPException:
            log.exception("Typed play could not post its picker")

    async def _addressed_present_npc(self, content: str, character: dict[str, Any]) -> str | None:
        """The present NPC an un-prefixed line addresses, or None.

        Cheap first: which NPC names the line could contain at all (pure string
        work over the catalogue). Only those few are checked for presence, so
        ordinary speech never pays for a presence lookup per NPC.
        """
        named = resolve_entities(content, WORLD.npcs)
        if not named:
            return None
        wt = await current_world_time()
        location = str(character.get("location") or "")
        present = [npc for npc in named[:4] if await current_npc_location(npc, wt.period) == location]
        return addressed_npc(content, present)

    async def _dispatch_typed(self, message: discord.Message, candidate: Candidate) -> None:
        interaction = MessageInteraction(message, self)
        try:
            await dispatch(interaction, candidate)
        except TypedPlayUnsupported as exc:
            await message.reply(f"That can't be done from a typed line: {exc}", mention_author=False)
        except Exception as exc:
            log.exception("Typed play dispatch failed: %s", candidate.id)
            try:
                await post_server_log(
                    message.guild, "Typed play dispatch failed",
                    f"{candidate.id} — {type(exc).__name__}: {str(exc)[:900]}",
                )
            except Exception:
                log.exception("Could not mirror typed-play failure to the log channel")
            await message.reply(
                "❌ That action could not be completed. The game state was rechecked and nothing was applied.",
                mention_author=False,
            )

    async def narrate_freeform(
        self, *, message: discord.Message, character: dict[str, Any], content: str,
        private_scene: Any, epic: bool, via: Any,
    ) -> None:
        """Free narration of a line that resolved to nothing - the pre-v0.21.1 path.

        Reached only by an explicit ask: an @mention, or the picker's
        "Narrate it". ``via`` is the picker's interaction when it came from
        there (its replies go through the interaction), else None (replies go
        to the message). The narrator is told this is a fixed-roll-less scene
        and decides nothing; the RAG memory row is written as before.
        """
        history = await DB.get_history(message.channel.id, 24)
        lineage_context = await DB.describe_lineage_context(message.author.id)
        scene_context = await NARRATOR_CONTEXT.build(
            character,
            scene_type=(f"private_{private_scene[0]}" if private_scene else "public_roleplay"),
            lineage_context=lineage_context,
            query_text=content,
        )
        async with message.channel.typing():
            try:
                narration = await NARRATOR.narrate_action(
                    character=character,
                    action=content,
                    history=history,
                    social_context=lineage_context,
                    scene_context=scene_context.text,
                    epic=epic,
                )
            except Exception:
                log.exception("Narration failed")
                await self._deliver(message, via, "The spiritual currents are unstable; narration failed. Try again shortly.")
                return

        await DB.add_history(
            message.channel.id,
            user_id=None,
            speaker="World",
            content=narration,
        )
        try:
            memory_kind, memory_salience = classify_memory(content, narration)
            # `location=` below stays the raw DB key (memory lookups elsewhere filter by
            # exact match against character.location); only the human-readable summary
            # text - which can feed straight into future narration - gets translated.
            location_label = await character_location_display(character)
            await DB.add_rag_memory(
                message.author.id, memory_kind=memory_kind, salience=memory_salience,
                location=str(character.get("location") or ""), source="freeform",
                game_minute=scene_context.game_minute,
                summary=(
                    f"At {location_label}, {character.get('name','the player')} acted/said: "
                    f"{content[:320]} | Observed response: {narration[:560]}"
                ),
            )
            await _remember_freeform_npc_scene(
                user_id=message.author.id, character=character, player_text=content,
                narration=narration, game_minute=scene_context.game_minute,
            )
        except Exception:
            log.exception("Failed to persist freeform RAG/NPC episodic memory")
        for i, chunk in enumerate(chunk_text(narration)):
            if i == 0:
                await self._deliver(message, via, chunk)
            else:
                await message.channel.send(chunk)

    @staticmethod
    async def _deliver(message: discord.Message, via: Any, text: str) -> None:
        if via is not None:
            try:
                if via.response.is_done():
                    await via.followup.send(text)
                else:
                    await via.response.send_message(text)
                return
            except discord.HTTPException:
                log.exception("Typed play could not deliver via the picker interaction")
        await message.reply(text, mention_author=False)

bot = XianxiaBot()


# Hubs report failures through the bot instance without importing main.py back
# into the hub module, keeping package dependencies acyclic.
bot.hub_error_reporter = post_server_log


