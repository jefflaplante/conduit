#!/usr/bin/env python3
"""ws-home.py: act as a rich client's home screen against a sandbox gateway.

    ws-home.py --dir SANDBOX tiles [--all]
    ws-home.py --dir SANDBOX swipe WIDGET_ID ITEM_ID ACTION_ID

`tiles` prints the home tiles (plugin tiles only unless --all) with their
rows. `swipe` sends one surface_item_action on the first list of the tile,
then prints the result and the item.state / widget.put frames that follow
for 12 seconds. Needs the websocket-client package (pip install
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


def rows(widget):
    lst = first_list(widget.get("root"))
    if not lst:
        return "(no list)"
    return ", ".join(f'{i["id"]}:{i.get("title", "")[:40]}' for i in lst.get("items", [])) or "(empty)"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dir", required=True, help="the sandbox directory")
    ap.add_argument("--port", type=int, help="default: the port in DIR/config.json")
    sub = ap.add_subparsers(dest="cmd", required=True)
    t = sub.add_parser("tiles")
    t.add_argument("--all", action="store_true")
    s = sub.add_parser("swipe")
    s.add_argument("widget")
    s.add_argument("item")
    s.add_argument("action")
    args = ap.parse_args()

    d = pathlib.Path(args.dir).expanduser()
    port = args.port or json.loads((d / "config.json").read_text())["port"]
    token = (d / "data" / "owner.token").read_text().strip()
    if not re.fullmatch(r"conduit_v1_[A-Za-z0-9_.-]+", token):
        raise SystemExit("DIR/data/owner.token does not hold a token")

    ws = websocket.create_connection(f"ws://127.0.0.1:{port}/ws",
                                     header=[f"Authorization: Bearer {token}"], timeout=5)
    ws.send(json.dumps({"type": "client_hello", "client": "sandbox-test", "version": "1",
                        "capabilities": ["surface.v1", "surface.home.v1", "surface.list.v1"]}))
    tiles = {}
    for f in frames(ws, 3):
        if f.get("type") == "surface_op" and f.get("scope") == "home" and f.get("op") == "snapshot":
            tiles = {w["id"]: w for w in f.get("widgets", [])}
            break
    if not tiles:
        raise SystemExit("no home snapshot: is surface.enabled true in the sandbox config?")

    if args.cmd == "tiles":
        for wid, w in sorted(tiles.items()):
            if args.all or wid.startswith("plugin."):
                print(f'{wid} | {w.get("title", "")} | {rows(w)}')
        return

    w = tiles.get(args.widget)
    lst = first_list(w.get("root")) if w else None
    if not lst:
        raise SystemExit(f"no tile {args.widget} with a list")
    ws.send(json.dumps({"type": "surface_item_action", "scope": "home", "widget_id": args.widget,
                        "node_id": lst.get("id"), "item_id": args.item, "action": args.action,
                        "op_id": str(uuid.uuid4())}))
    for f in frames(ws, 12):
        kind = f.get("type")
        if kind == "surface_item_result":
            print("result:", {k: f.get(k) for k in ("ok", "state", "code", "undo_ms") if f.get(k) is not None})
        elif kind == "surface_op" and f.get("scope") == "home" and f.get("op") == "item.state":
            print("item.state", f.get("item_id"), json.dumps(f.get("state")))
        elif kind == "surface_op" and f.get("scope") == "home" and f.get("op") == "widget.put":
            print("widget.put", f["widget"]["id"], "|", rows(f["widget"]))
    ws.close()


if __name__ == "__main__":
    main()
