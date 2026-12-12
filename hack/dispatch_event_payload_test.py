"""reusable-dispatch.yml never hands an agent part of a /fs-* command (#10345).

A command comment up to the cap is carried whole. One over the cap is refused:
the route job reports it as too long instead of building a payload, and the
command-too-long job replies on the issue or pull request.

The tests run the steps' own scripts, taken from the workflow file, so they
fail if the cap or the behaviour in the workflow changes.
"""

import json
import os
import shutil
import stat
import subprocess
from pathlib import Path

import pytest
import yaml

ROOT = Path(__file__).resolve().parent.parent
WORKFLOW = ROOT / ".github" / "workflows" / "reusable-dispatch.yml"

COMMAND_CAP = 8192
OTHER_CAP = 4096
# Linux refuses one environment variable over 128 KiB (MAX_ARG_STRLEN).
ENV_ENTRY_LIMIT = 128 * 1024
BASH = shutil.which("bash") or "/bin/bash"
# The fix agent's pre-script (fullsend-ai/agents, pre-fix.sh) refuses a
# HUMAN_INSTRUCTION over this.


def workflow() -> dict:
    return yaml.safe_load(WORKFLOW.read_text())


def payload_script() -> str:
    steps = workflow()["jobs"]["route"]["steps"]
    (step,) = [s for s in steps if s.get("id") == "payload"]
    return step["run"]


def run_payload_step(tmp_path: Path, event: dict) -> dict[str, str]:
    """Run the step on event and return the outputs it wrote."""
    event_path = tmp_path / "event.json"
    event_path.write_text(json.dumps(event))
    output_path = tmp_path / "output"
    output_path.write_text("")
    env = {
        "PATH": os.environ["PATH"],
        "GITHUB_EVENT_PATH": str(event_path),
        "GITHUB_OUTPUT": str(output_path),
        "PR_HEAD_JSON": "",
    }
    subprocess.run([BASH, "-c", payload_script()], env=env, check=True)
    outputs: dict[str, str] = {}
    lines = iter(output_path.read_text().splitlines())
    for line in lines:
        if "<<" in line.split("=", 1)[0]:
            name, delim = line.split("<<", 1)
            outputs[name] = "\n".join(iter(lambda: next(lines), delim))
        else:
            name, value = line.split("=", 1)
            outputs[name] = value
    return outputs


def comment_event(body: object) -> dict:
    return {"issue": {"number": 7, "html_url": "u"}, "comment": {"id": 3, "body": body}}


def body_of(tmp_path: Path, body: object) -> object:
    outputs = run_payload_step(tmp_path, comment_event(body))
    assert "command_too_long" not in outputs
    payload = json.loads(outputs["event_payload"])
    assert payload["comment"]["id"] == 3
    return payload["comment"]["body"]


@pytest.mark.parametrize("command", ["/fs-fix", "/fs-code", "/fs-retro", "/fs-custom"])
def test_command_longer_than_old_cap_is_carried_whole(tmp_path: Path, command: str) -> None:
    body = f"{command} " + "x" * 5000 + " SENTINEL"
    assert body_of(tmp_path, body) == body


def test_command_at_cap_is_carried_whole(tmp_path: Path) -> None:
    body = "/fs-fix " + "x" * (COMMAND_CAP - len("/fs-fix "))
    assert len(body) == COMMAND_CAP
    assert body_of(tmp_path, body) == body


@pytest.mark.parametrize("over", [1, 60000])
def test_command_over_cap_is_refused_not_cut(tmp_path: Path, over: int) -> None:
    body = "/fs-fix " + "x" * (COMMAND_CAP - len("/fs-fix ") + over)
    outputs = run_payload_step(tmp_path, comment_event(body))
    assert outputs == {
        "command_too_long": "true",
        "command_chars": str(COMMAND_CAP + over),
        "command_limit": str(COMMAND_CAP),
    }


def test_cap_counts_code_points_not_bytes(tmp_path: Path) -> None:
    body = "/fs-fix " + "😀" * (COMMAND_CAP - len("/fs-fix "))
    assert body_of(tmp_path, body) == body
    outputs = run_payload_step(tmp_path, comment_event(body + "😀"))
    assert outputs["command_too_long"] == "true"


def test_command_after_leading_whitespace_is_a_command(tmp_path: Path) -> None:
    body = "  /fs-code " + "x" * 5000
    assert body_of(tmp_path, body) == body
    outputs = run_payload_step(tmp_path, comment_event("  /fs-code " + "x" * COMMAND_CAP))
    assert outputs["command_too_long"] == "true"


def test_other_comment_is_cut_to_the_old_cap_and_never_refused(tmp_path: Path) -> None:
    got = body_of(tmp_path, "please look at this " + "x" * 20000)
    assert isinstance(got, str)
    assert len(got) == OTHER_CAP


def test_fs_later_in_the_comment_is_not_a_command(tmp_path: Path) -> None:
    got = body_of(tmp_path, "see /fs-fix " + "x" * 20000)
    assert isinstance(got, str)
    assert len(got) == OTHER_CAP


def test_missing_body_and_missing_comment(tmp_path: Path) -> None:
    assert body_of(tmp_path, None) is None
    outputs = run_payload_step(tmp_path, {"issue": {"number": 7, "html_url": "u"}})
    assert json.loads(outputs["event_payload"])["comment"] is None


def test_largest_command_fits_one_environment_variable(tmp_path: Path) -> None:
    # Every code point of a control-character body needs a six-byte JSON
    # escape, the longest jq writes.
    body = "/fs-fix " + "\u0001" * (COMMAND_CAP - len("/fs-fix "))
    outputs = run_payload_step(tmp_path, comment_event(body))
    assert len(outputs["event_payload"].encode()) < ENV_ENTRY_LIMIT


def test_no_stage_runs_for_a_refused_command() -> None:
    jobs = workflow()["jobs"]
    outputs = jobs["route"]["outputs"]
    assert "steps.payload.outputs.command_too_long != 'true'" in outputs["stage"]
    assert outputs["command_limit"] == "${{ steps.payload.outputs.command_limit }}"
    # fullsend dispatch writes these when it refuses a command for the
    # agents it matched (refuseOverLongCommand in internal/cli/dispatch.go).
    harness = jobs["harness-dispatch"]["outputs"]
    for name in ("command_too_long", "command_chars", "command_limit", "command_agents"):
        assert harness[name] == f"${{{{ steps.dispatch.outputs.{name} }}}}"
    job = jobs["command-too-long"]
    assert job["needs"] == ["route", "harness-dispatch"]
    assert "always()" in job["if"]
    assert "needs.route.outputs.command_too_long == 'true'" in job["if"]
    assert "needs.harness-dispatch.outputs.command_too_long == 'true'" in job["if"]
    assert job["permissions"] == {"issues": "write", "pull-requests": "write"}


COMMENT_URL = "https://github.com/o/r/issues/7#issuecomment-3"


def run_reply_step(tmp_path: Path, **overrides: str) -> tuple[int, str]:
    """Run the reply step with a stand-in gh; return its exit code and the comment body."""
    (step,) = workflow()["jobs"]["command-too-long"]["steps"]
    body_path = tmp_path / "gh-body"
    fake_gh = tmp_path / "bin" / "gh"
    fake_gh.parent.mkdir()
    # Records the endpoint and the value of -f body=...
    fake_gh.write_text(
        "#!/usr/bin/env bash\n"
        f'printf \'%s\\n\' "$2" > "{body_path}"\n'
        'for a in "$@"; do\n'
        f'  [[ "$a" == body=* ]] && printf \'%s\\n\' "${{a#body=}}" >> "{body_path}"\n'
        "done\n"
        "exit 0\n"
    )
    fake_gh.chmod(fake_gh.stat().st_mode | stat.S_IXUSR)
    env = {
        "PATH": f"{fake_gh.parent}:{os.environ['PATH']}",
        "REPOSITORY": "o/r",
        "NUMBER": "7",
        "COMMENT_URL": COMMENT_URL,
        "ROUTE_TOO_LONG": "",
        "ROUTE_CHARS": "",
        "ROUTE_LIMIT": "",
        "ROUTE_AGENT": "",
        "HARNESS_TOO_LONG": "",
        "HARNESS_CHARS": "",
        "HARNESS_LIMIT": "",
        "HARNESS_AGENTS": "",
    }
    env.update(overrides)
    result = subprocess.run([BASH, "-c", step["run"]], env=env, check=False)
    return result.returncode, body_path.read_text() if body_path.exists() else ""


def test_reply_for_a_built_in_agent(tmp_path: Path) -> None:
    code, body = run_reply_step(
        tmp_path, ROUTE_TOO_LONG="true", ROUTE_CHARS="9000", ROUTE_LIMIT="8192", ROUTE_AGENT="fix"
    )
    assert code == 0
    assert body.startswith("repos/o/r/issues/7/comments\n")
    assert "9000 characters long" in body
    assert "**not run**" in body
    assert COMMENT_URL in body
    assert f"- the `fix` agent (limit {COMMAND_CAP} characters)" in body
    assert "4096" not in body


def test_reply_for_agents_fullsend_dispatch_refused(tmp_path: Path) -> None:
    code, body = run_reply_step(
        tmp_path,
        HARNESS_TOO_LONG="true",
        HARNESS_CHARS="5000",
        HARNESS_LIMIT="4096",
        HARNESS_AGENTS="alpha,beta-2",
    )
    assert code == 0
    assert "5000 characters long" in body
    assert "- the `alpha` agent (limit 4096 characters)" in body
    assert "- the `beta-2` agent (limit 4096 characters)" in body
    assert str(COMMAND_CAP) not in body


def test_reply_lists_both_when_both_refused(tmp_path: Path) -> None:
    code, body = run_reply_step(
        tmp_path,
        ROUTE_TOO_LONG="true",
        ROUTE_CHARS="9000",
        ROUTE_LIMIT="8192",
        ROUTE_AGENT="fix",
        HARNESS_TOO_LONG="true",
        HARNESS_CHARS="9000",
        HARNESS_LIMIT="4096",
        HARNESS_AGENTS="alpha",
    )
    assert code == 0
    assert f"- the `fix` agent (limit {COMMAND_CAP} characters)" in body
    assert "- the `alpha` agent (limit 4096 characters)" in body


def test_reply_never_echoes_an_unexpected_agent_name(tmp_path: Path) -> None:
    code, body = run_reply_step(
        tmp_path,
        ROUTE_TOO_LONG="true",
        ROUTE_CHARS="9000",
        ROUTE_LIMIT="8192",
        ROUTE_AGENT="fix`<b>",
        HARNESS_TOO_LONG="true",
        HARNESS_CHARS="9000",
        HARNESS_LIMIT="4096",
        HARNESS_AGENTS="a b,[x](y)",
    )
    assert code == 0
    assert "<b>" not in body
    assert "[x](y)" not in body
    assert f"- the built-in agent (limit {COMMAND_CAP} characters)" in body
    assert "- the matched agents (limit 4096 characters)" in body


@pytest.mark.parametrize(
    "overrides",
    [
        {"ROUTE_TOO_LONG": "true", "ROUTE_CHARS": "", "ROUTE_AGENT": "fix"},
        {"ROUTE_TOO_LONG": "true", "ROUTE_CHARS": "9000; rm", "ROUTE_AGENT": "fix"},
        {
            "HARNESS_TOO_LONG": "true",
            "HARNESS_CHARS": "5000",
            "HARNESS_LIMIT": "",
            "HARNESS_AGENTS": "alpha",
        },
        {
            "ROUTE_TOO_LONG": "true",
            "ROUTE_CHARS": "9000",
            "ROUTE_LIMIT": "8192",
            "ROUTE_AGENT": "fix",
            "NUMBER": "",
        },
    ],
)
def test_reply_step_fails_without_posting_on_bad_values(
    tmp_path: Path, overrides: dict[str, str]
) -> None:
    code, body = run_reply_step(tmp_path, **overrides)
    assert code != 0
    assert body == ""
