"""Build direct PR callers only for the emulator, which cannot emit workflow_run."""

import json
import sys
from pathlib import Path

templates, state = (Path(arg).resolve() for arg in sys.argv[1:])
shim = templates / "shim-per-repo.yaml"
relay = templates / "fork-pr-per-repo.yaml"
events = relay.read_text().split("\non:\n", 1)[1].split("\npermissions:", 1)[0]
caller = shim.read_text().replace("\non:\n", "\non:\n" + events, 1)
dispatch = "  dispatch:\n    if: >-\n"
if dispatch not in caller or "  pull_request:" not in events:
    raise SystemExit("Cannot construct the direct PR caller for the GitHub emulator")
guard = """      (github.event_name != 'pull_request' && github.event_name != 'pull_request_review'
       || (github.event.pull_request.head.repo.id == github.repository_id
        && github.event.pull_request.head.ref != 'fullsend/scaffold-install')) &&
"""
direct = state / "direct-shim.yaml"
direct.write_text(caller.replace(dispatch, dispatch + guard, 1))
unused = state / "unused-relay.yaml"
unused.write_text(relay.read_text().replace("    if: >-\n", "    if: >-\n      false &&\n", 1))
overrides = {str(shim): str(direct), str(relay): str(unused)}
(state / "pr-overlay.json").write_text(json.dumps({"Replace": overrides}))
