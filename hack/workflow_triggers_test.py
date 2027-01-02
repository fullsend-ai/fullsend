"""No workflow in .github/workflows/ or the shipped scaffold templates may
trigger on pull_request_target (#9245).

GitHub blocks pull_request_target by default on public repos from 2026-12-02,
and a blocked run ends in startup_failure, which cannot be re-run. Same-repo
PRs use pull_request; fork PRs run e2e through a maintainer's /ok-to-test
comment (e2e-ok-to-test.yml), and fullsend reaches fork PRs through the fork
PR stub and the shim's workflow_run trigger. The check reads the `on:` keys,
so a workflow that only compares github.event_name strings (reusable-dispatch.yml) passes.
"""

import re
from pathlib import Path

import pytest
import yaml

ROOT = Path(__file__).resolve().parent.parent
WORKFLOWS = ROOT / ".github" / "workflows"
# Workflows `fullsend repos install` ships to every enrolled repository: the
# shim and the fork pull request stub among them.
TEMPLATES = ROOT / "internal" / "scaffold" / "fullsend-repo" / "templates"


def triggers(path: Path) -> set[str]:
    doc = yaml.safe_load(path.read_text()) or {}
    # YAML 1.1 reads a bare `on` key as boolean True.
    on = doc.get("on", doc.get(True))
    if isinstance(on, str):
        return {on}
    if isinstance(on, list):
        return set(on)
    if isinstance(on, dict):
        return set(on)
    return set()


FILES = sorted(
    p for d in (WORKFLOWS, TEMPLATES) for p in d.iterdir() if p.suffix in {".yml", ".yaml"}
)


@pytest.mark.parametrize("path", FILES, ids=lambda p: str(p.relative_to(ROOT)))
def test_no_pull_request_target_trigger(path: Path) -> None:
    assert "pull_request_target" not in triggers(path)


def test_mint_deploy_app_ids_match_roles() -> None:
    workflow = yaml.safe_load((WORKFLOWS / "mint-deploy.yml").read_text())
    deploy_step = next(
        step
        for step in workflow["jobs"]["deploy"]["steps"]
        if step.get("name") == "Deploy public mint Worker with production App keys"
    )
    run = deploy_step["run"]
    roles_match = re.search(r'^\s*--roles\s+"?([^\s"\\]+)', run, re.MULTILINE)
    assert roles_match, "mint deploy step must declare its --roles list"
    roles = roles_match.group(1).split(",")

    pairs = re.findall(r'--app-id\s+"([^=]+)=\$\{([A-Z0-9_]+)\}"', run)
    assert [role for role, _ in pairs] == roles
    expected_vars = [f"FULLSEND_{role.upper()}_APP_ID" for role in roles]
    assert [env_var for _, env_var in pairs] == expected_vars
    for env_var in expected_vars:
        assert deploy_step["env"][env_var] == f"${{{{ vars.{env_var} }}}}"

    guard_start = run.index("for app_id_var in")
    guard_end = run.index("\ndone", guard_start)
    guard_block = run[guard_start:guard_end]
    assert re.findall(r"FULLSEND_[A-Z0-9_]+_APP_ID", guard_block) == expected_vars
    assert 'echo "::error::Required environment variable ${app_id_var} is empty"' in guard_block
    assert "exit 1" in guard_block


def test_mint_deploy_configures_dns_replacement_and_github_status_auth() -> None:
    workflow = yaml.safe_load((WORKFLOWS / "mint-deploy.yml").read_text())
    deploy_step = next(
        step
        for step in workflow["jobs"]["deploy"]["steps"]
        if step.get("name") == "Deploy public mint Worker with production App keys"
    )
    run = deploy_step["run"]
    args_start = run.index("mint_deploy_args=(")
    args_end = run.index(")", args_start)
    deploy_args = run[args_start:args_end]
    assert deploy_args.count("--replace-conflicting-dns-records") == 1
    assert deploy_args.count('--status-auth "oidc,github"') == 1
    assert deploy_args.count('--status-github-group "fullsend-ai/admins"') == 1
    assert 'go run ./cmd/fullsend mint deploy "${mint_deploy_args[@]}"' in run


def test_trigger_parser_reads_on_keys(tmp_path: Path) -> None:
    wf = tmp_path / "x.yml"
    wf.write_text("on:\n  pull_request_target:\n    types: [opened]\n")
    assert triggers(wf) == {"pull_request_target"}
    wf.write_text("on: [push, pull_request_target]\n")
    assert triggers(wf) == {"push", "pull_request_target"}
    wf.write_text(
        "on: workflow_call\njobs:\n  a:\n    if: github.event_name == 'pull_request_target'\n"
    )
    assert triggers(wf) == {"workflow_call"}
