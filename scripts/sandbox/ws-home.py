#!/usr/bin/env python3
"""ws-home.py: act as a rich client's home screen against a sandbox gateway.

    ws-home.py --dir SANDBOX tiles [--all]
    ws-home.py --dir SANDBOX swipe WIDGET_ID ITEM_ID ACTION_ID [--option N] [--text LINE]
    ws-home.py --dir SANDBOX compose WIDGET_ID LINE
    ws-home.py --dir SANDBOX button WIDGET_ID ACTION_ID

`tiles` prints the home tiles (plugin tiles only unless --all) with their
rows. `swipe` sends one surface_item_action on the first list of the tile
(--option for an action with options, --text for one with input),
`compose` sends a line to the tile's first list with a compose line, and
`button` taps an action node. Each then prints the result and the
item.state / widget.put frames that follow for 12 seconds. --v1 connects
as a client from before surface.list.v2, to see the form it is sent. Needs the websocket-client package (pip install
websocket-client). See docs/sandbox.md.
"""
import argparse
import json
import pathlib
import re
import time
import uuid

import websocket  # websocket-client


def frames(ws, seconds):
    end = time.time() + seconds
    while time.time() < end:
        ws.settimeout(max(0.1, end - time.time()))
        try:
            yield json.loads(ws.recv())
        except websocket.WebSocketTimeoutException:
            return


def first_list(node):
    if not isinstance(node, dict):
        return None
    if node.get("type") == "list":
        return node
    for child in node.get("children") or []:
        found = first_list(child)
        if found:
            return found
    return None


def lists(node):
    if not isinstance(node, dict):
        return
    if node.get("type") == "list":
        yield node
    for child in node.get("children") or []:
        yield from lists(child)


def buttons(node):
    if not isinstance(node, dict):
        return
    if node.get("type") == "action":
        yield node
    for child in node.get("children") or []:
        yield from buttons(child)


def node_types(node, out=None):
    """Counts the node types under node: 'grid 2, gauge 3'."""
    out = {} if out is None else out
    if isinstance(node, dict):
        name = node.get("type", "?")
        if name == "chart":
            name = "chart(" + node.get("kind", "line") + (", reference" if "reference" in node else "") + ")"
        out[name] = out.get(name, 0) + 1
        for child in node.get("children") or []:
            node_types(child, out)
    return out


def rows(widget):
    found = list(lists(widget.get("root")))
    out = []
    for lst in found:
        out.append(", ".join(f'{i["id"]}:{i.get("icon", "")}:{i.get("title", "")[:40]}' for i in lst.get("items", []))
                   or "(empty)")
    marks = [f'{b.get("action_id")}{"*" if b.get("on") else ""}' for b in buttons(widget.get("root"))]
    if marks:
        out.append("buttons " + " ".join(marks))
    return " || ".join(out) or "(no list)"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dir", required=True, help="the sandbox directory")
    ap.add_argument("--port", type=int, help="default: the port in DIR/config.json")
    ap.add_argument("--v1", action="store_true", help="do not declare surface.list.v2")
    ap.add_argument("--no-health", action="store_true", help="do not declare surface.health.v1")
    ap.add_argument("--media", action="store_true", help="declare surface.media.v1 and surface.sheet.v1")
    sub = ap.add_subparsers(dest="cmd", required=True)
    t = sub.add_parser("tiles")
    t.add_argument("--all", action="store_true")
    t.add_argument("--nodes", action="store_true", help="list each tile's node types in place of its rows")
    s = sub.add_parser("swipe")
    s.add_argument("widget")
    s.add_argument("item")
    s.add_argument("action")
    s.add_argument("--option", type=int)
    s.add_argument("--text")
    c = sub.add_parser("compose")
    c.add_argument("widget")
    c.add_argument("text")
    b = sub.add_parser("button")
    b.add_argument("widget")
    b.add_argument("action")
    sl = sub.add_parser("slider")
    sl.add_argument("widget")
    sl.add_argument("node")
    sl.add_argument("value", type=float)
    args = ap.parse_args()

    d = pathlib.Path(args.dir).expanduser()
    port = args.port or json.loads((d / "config.json").read_text())["port"]
    token = (d / "data" / "owner.token").read_text().strip()
    if not re.fullmatch(r"conduit_v1_[A-Za-z0-9_.-]+", token):
        raise SystemExit("DIR/data/owner.token does not hold a token")

    ws = websocket.create_connection(f"ws://127.0.0.1:{port}/ws",
                                     header=[f"Authorization: Bearer {token}"], timeout=5)
    ws.send(json.dumps({"type": "client_hello", "client": "sandbox-test", "version": "1",
                        "capabilities": ["surface.v1", "surface.home.v1", "surface.home.pages.v1", "surface.list.v1"]
                        + ([] if args.v1 else ["surface.list.v2"])
                        + ([] if args.no_health else ["surface.health.v1"])
                        + (["surface.media.v1", "surface.sheet.v1"] if args.media or args.cmd == "slider" else [])}))
    tiles, pages = {}, {}
    for f in frames(ws, 3):
        if f.get("type") == "surface_op" and f.get("scope") == "home" and f.get("op") == "snapshot":
            tiles = {w["id"]: w for w in f.get("widgets", [])}
            pages = {p["id"]: p.get("name", "") for p in f.get("pages") or []}
            break
    if not tiles:
        raise SystemExit("no home snapshot: is surface.enabled true in the sandbox config?")

    if args.cmd == "tiles":
        for wid, w in sorted(tiles.items()):
            if args.all or wid.startswith("plugin."):
                where = f'{pages.get(w.get("page"), w.get("page") or "-")} #{w.get("order", "-")}'
                shown = rows(w)
                if args.nodes:
                    shown = ", ".join(f"{k} {n}" for k, n in sorted(node_types(w.get("root")).items()))
                print(f'{wid} | {where} | {w.get("title", "")} | {shown}')
        return

    w = tiles.get(args.widget)
    if not w:
        raise SystemExit(f"no tile {args.widget}")
    if args.cmd == "button":
        ws.send(json.dumps({"type": "surface_event", "action_id": args.action, "widget_id": args.widget,
                            "request_id": "act_" + str(uuid.uuid4())}))
    elif args.cmd == "slider":
        ws.send(json.dumps({"type": "surface_slider", "scope": "home", "widget_id": args.widget,
                            "node_id": args.node, "value": args.value, "request_id": "sld_" + str(uuid.uuid4())}))
    elif args.cmd == "compose":
        lst = next((l for l in lists(w.get("root")) if l.get("compose")), None)
        if not lst:
            raise SystemExit(f"no list with a compose line on {args.widget}")
        ws.send(json.dumps({"type": "surface_compose", "scope": "home", "widget_id": args.widget,
                            "node_id": lst.get("id"), "text": args.text, "op_id": str(uuid.uuid4())}))
    else:
        lst = next((l for l in lists(w.get("root")) if any(i["id"] == args.item for i in l.get("items", []))),
                   first_list(w.get("root")))
        if not lst:
            raise SystemExit(f"no tile {args.widget} with a list")
        frame = {"type": "surface_item_action", "scope": "home", "widget_id": args.widget,
                 "node_id": lst.get("id"), "item_id": args.item, "action": args.action,
                 "op_id": str(uuid.uuid4())}
        if args.option is not None:
            frame["option"] = args.option
        if args.text is not None:
            frame["text"] = args.text
        ws.send(json.dumps(frame))
    for f in frames(ws, 12):
        kind = f.get("type")
        if kind == "surface_ack":
            print("ack:", {k: f.get(k) for k in ("ok", "action_id", "widget_id")})
        elif kind == "error_response":
            print("error:", {k: f.get(k) for k in ("code", "message", "widget_id")})
        elif kind == "surface_item_result":
            print("result:", {k: f.get(k) for k in ("ok", "state", "code", "undo_ms") if f.get(k) is not None})
        elif kind == "surface_op" and f.get("scope") == "home" and f.get("op") == "item.state":
            print("item.state", f.get("item_id"), json.dumps(f.get("state")))
        elif kind == "surface_op" and f.get("scope") == "home" and f.get("op") == "widget.put":
            print("widget.put", f["widget"]["id"], "|", rows(f["widget"]))
    ws.close()


if __name__ == "__main__":
    main()
