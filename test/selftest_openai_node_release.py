#!/usr/bin/env python3
"""Self-test (router 0.11.0 / agent 0.22.0): freeing the GPU from an OpenAI-compatible node.

An OpenAI-compatible server cannot unload its model. When the node turns busy (a game), the router orders the agent to
stop the server ({"t":"upstream-hold"}); when the node is free again, prewarm orders a start ({"t":"upstream-release"});
a request for a stopped server's model starts it and waits until the agent reports it loaded. Checks against a fake
tunnel that records the orders. Runs without network, agent or server."""
import asyncio
import os
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "router"))
from skirnir_router import config, nodes, openai_node, poll, proxy, state  # noqa: E402

FAILS = []
MODEL = "big-moe"


def check(name, cond, info=""):
    print(("PASS " if cond else "FAIL ") + name + (f"  [{info}]" if info else ""))
    if not cond:
        FAILS.append(name)


class FakeWS:
    def __init__(self):
        self.sent = []

    async def send_json(self, msg):
        self.sent.append(msg)


class FakeTunnel:
    def __init__(self):
        self.lock = asyncio.Lock()
        self.ws = FakeWS()

    def name(self):
        return "fake"


def node(releasable=True):
    n = nodes.Node("strata-box", {"upstream_api": "openai", "upstream_releasable": releasable, "vram_total_gib": 32})
    n.tunnel = FakeTunnel()
    return n


def push(n, ps, upstream_state=None, now=None):
    msg = {"up": True, "rev": 1, "tags": [{"name": MODEL, "digest": f"openai:{MODEL}"}], "ps": ps}
    if upstream_state:
        msg["upstream_state"] = upstream_state
    poll.apply_ollama_push(n, msg, now or time.time())


LOADED = [{"name": MODEL, "digest": f"openai:{MODEL}", "size_vram": 0, "context_length": 131072}]


async def agent_loads_after(target, delay):
    await asyncio.sleep(delay)
    push(target, LOADED)


async def settle():
    for _ in range(5):
        await asyncio.sleep(0)


async def main():
    state.CFG = config.Config(os.path.join(HERE, "..", "router", "config.example.yaml"), use_overrides=False)
    state.CFG.prewarm_on_online = False
    state.CFG.unload_on_busy = True
    state.CFG.unload_on_busy_interval_s = 0
    poll.evaluate = lambda node, now: None   # the busy/free state machine is set by hand here

    # --- busy -> hold ---
    n = node()
    push(n, LOADED)
    check("agent report: model loaded, no upstream state", n.is_loaded(MODEL) and n.upstream_state == "")
    n.state = "busy"
    poll.busy_unload_check(n, time.time())
    await settle()
    check("busy with the model loaded -> upstream-hold sent (size 0 does not hide it)",
          n.tunnel.ws.sent == [{"t": "upstream-hold"}] and n.upstream_order == "hold", str(n.tunnel.ws.sent))

    push(n, [], upstream_state="held")
    check("agent reports held: up, nothing loaded, state held", n.upstream_state == "held" and not n.loaded and n.state != "offline")
    n.tunnel.ws.sent.clear()
    poll.busy_unload_check(n, time.time())
    await settle()
    check("held and nothing loaded -> no further order", n.tunnel.ws.sent == [])

    # --- not while a request runs, not for busy_ok models, not without the agent fact ---
    m = node()
    push(m, LOADED)
    m.state = "busy"
    m.inflight_models[MODEL] = 1
    await poll.unload_big_models(m)
    check("request running on the server -> no hold yet", m.tunnel.ws.sent == [])
    m.inflight_models[MODEL] = 0
    state.CFG.busy_ok_models.add(MODEL)
    await poll.unload_big_models(m)
    check("busy_ok model may stay during a game -> no hold", m.tunnel.ws.sent == [])
    state.CFG.busy_ok_models.discard(MODEL)
    k = node(releasable=False)
    push(k, LOADED)
    k.state = "busy"
    poll.busy_unload_check(k, time.time())
    await settle()
    check("agent without upstream_release -> no order (node just skipped while busy)", k.tunnel.ws.sent == [])

    # --- free again -> prewarm releases ---
    n.state, n.hb_ts, n.foreign_since, n.free_at = "free", time.time(), None, time.time()
    n.tunnel.ws.sent.clear()
    await poll.prewarm(n, 0, "free", since=n.free_at)
    check("free again after a hold -> prewarm sends upstream-release", n.tunnel.ws.sent == [{"t": "upstream-release"}], str(n.tunnel.ws.sent))
    push(n, [], upstream_state="starting")
    check("agent reports starting: still up, nothing loaded", n.upstream_state == "starting" and n.state == "free" and not n.loaded)
    push(n, LOADED)
    check("server answers again: loaded, no upstream state", n.is_loaded(MODEL) and n.upstream_state == "")
    n.tunnel.ws.sent.clear()
    await poll.prewarm(n, 0, "free", since=n.free_at)
    check("prewarm with the server running -> nothing to do", n.tunnel.ws.sent == [])

    n.game_since, n.game_heavy = time.time(), True
    push(n, [], upstream_state="held")
    await poll.prewarm(n, 0, "free", since=n.free_at)
    check("held while a heavy game runs -> no release", n.tunnel.ws.sent == [])
    n.game_since, n.game_heavy = None, False

    # ADR-0227: under the router's memory pressure the held server is still released for a node whose agent checks the
    # RAM itself (upstream_ram_check): the release stops the standby first, and the agent decides the RAM (ADR-0226).
    n.tunnel.ws.sent.clear()
    n.mem_pressure, n.memory = True, {"ram_available_gib": 6.5, "commit_free_gib": 40.0, "ram_total_gib": 63.6}
    n.upstream_ram_check = True
    await poll.prewarm(n, 0, "free", since=n.free_at)
    check("prewarm under memory pressure with upstream_ram_check: upstream-release sent",
          n.tunnel.ws.sent == [{"t": "upstream-release"}], str(n.tunnel.ws.sent))
    n.tunnel.ws.sent.clear()
    n.upstream_ram_check = False
    await poll.prewarm(n, 0, "free", since=n.free_at)
    check("prewarm under memory pressure without the fact: no release", n.tunnel.ws.sent == [], str(n.tunnel.ws.sent))
    n.mem_pressure, n.memory = False, None

    # --- a request needs the model of a held server ---
    r = node()
    push(r, [], upstream_state="held")
    r.state = "free"

    async def agent_loads():
        await asyncio.sleep(0.2)
        push(r, LOADED)
    task = asyncio.ensure_future(agent_loads())
    ok = await openai_node.ensure_loaded(r, MODEL, timeout_s=5)
    await task
    check("request on a held server: release sent, waits until loaded", ok and r.tunnel.ws.sent == [{"t": "upstream-release"}], str(r.tunnel.ws.sent))

    s = node()
    push(s, [], upstream_state="starting")
    s.state = "free"
    t0 = time.time()
    ok = await openai_node.ensure_loaded(s, MODEL, timeout_s=1)
    check("starting server that does not load in time -> False after the wait, no extra order (already starting)",
          not ok and s.tunnel.ws.sent == [] and time.time() - t0 >= 1)
    u = node(releasable=False)
    push(u, [], upstream_state="held")
    check("cannot be started by the router -> False at once", await openai_node.ensure_loaded(u, MODEL, timeout_s=5) is False)

    # ADR-0223: a request waits for the release within its admission deadline, not the fixed start-wait default.
    r2 = node()
    push(r2, [], upstream_state="held")
    r2.state = "free"
    later = asyncio.ensure_future(agent_loads_after(r2, 0.4))
    ok = await openai_node.ensure_loaded(r2, MODEL, timeout_s=0.1, deadline=time.time() + 3)
    await later
    check("deadline overrides the short timeout: a long release still waits for the server", ok is True,
          f"ok={ok} after {time.time():.1f}")
    s2 = node()
    push(s2, [], upstream_state="starting")
    s2.state = "free"
    t0 = time.time()
    ok = await openai_node.ensure_loaded(s2, MODEL, timeout_s=30, deadline=time.time() + 0.2)
    check("an earlier deadline bounds the wait instead of timeout_s", ok is False and time.time() - t0 < 1.5,
          f"ok={ok} after {time.time() - t0:.2f} s")
    # Review: a deadline that has already passed must send no release or hold order.
    e = node()
    push(e, [], upstream_state="held")
    e.state = "free"
    ok = await openai_node.ensure_loaded(e, MODEL, timeout_s=5, deadline=time.time() - 1)
    check("expired deadline -> no release order", ok is False and e.tunnel.ws.sent == [], str(e.tunnel.ws.sent))
    e2 = node()
    push(e2, [], upstream_state="answering")
    e2.state = "free"
    ok = await openai_node.ensure_standby(e2, "some-standby-model", timeout_s=5, deadline=time.time() - 1)
    check("expired deadline -> no hold order", ok is False and e2.tunnel.ws.sent == [], str(e2.tunnel.ws.sent))

    # dispatch hands the admission deadline to the relay (and therefore to its release/standby waits)
    seen = {}

    class FakeRelay:
        def __init__(self, request, path, body, role, tier, ctx, node, tier_idx, shape, req, deadline=None):
            seen["deadline"] = deadline

        async def run(self):
            return "relay-ran"

    class Raw:
        def get(self, key, default=None):
            return default

    real_relay = proxy._Relay
    proxy._Relay = FakeRelay
    try:
        deadline = time.time() + 42
        answer = await proxy.dispatch(Raw(), "/api/chat", {"messages": []}, {"name": "r", "exposed": "r", "tiers": []},
                                      {"model": MODEL, "num_ctx": 4096}, 4096, n, 0, deadline=deadline)
    finally:
        proxy._Relay = real_relay
    check("dispatch passes the admission deadline to the relay", answer == "relay-ran" and seen.get("deadline") == deadline, str(seen))

    snap = n.snapshot(time.time())
    check("/admin/state shows the upstream (api, releasable, state, last order)",
          snap.get("upstream", {}).get("releasable") is True and snap["upstream"]["state"] in ("held", "starting", "answering"), str(snap.get("upstream")))


asyncio.run(main())
print(f"\n{'ALLE OK' if not FAILS else str(len(FAILS)) + ' FEHLER: ' + ', '.join(FAILS)}")
sys.exit(1 if FAILS else 0)
