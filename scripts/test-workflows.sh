#!/usr/bin/env bash
# Behavioral policy checks for the repository's GitHub Actions workflows and
# Dependabot configuration, evaluated against parsed YAML fields (PyYAML) so
# harmless formatting, key-order, and step-title changes do not cause failures.
#
# The single release packaging implementation (scripts/package-release.sh) is
# checked for its deterministic build/archive flags; its behavior is exercised
# by scripts/test-release.sh, not here.
#
# Usage: scripts/test-workflows.sh [--self-test]
#   --self-test  additionally applies harmless and malicious workflow mutations
#                to temporary copies and requires the checks to pass/fail
#                accordingly.
#
# Security-selected checks run unconditionally: if python3 or PyYAML is
# unavailable this script fails rather than skipping the checks.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
self_test=0
for arg in "$@"; do
  case $arg in
    --self-test) self_test=1 ;;
    *) echo "usage: scripts/test-workflows.sh [--self-test]" >&2; exit 2 ;;
  esac
done

if ! command -v python3 >/dev/null 2>&1; then
  echo 'FAIL: python3 is required for workflow policy checks' >&2
  exit 1
fi
if ! python3 -c 'import yaml' >/dev/null 2>&1; then
  echo 'FAIL: PyYAML is required for workflow policy checks; install it (e.g. python3 -m pip install PyYAML) instead of skipping these checks' >&2
  exit 1
fi

python3 - "$repo_root" "$self_test" <<'PY'
import pathlib
import re
import shutil
import sys
import tempfile

import yaml

repo_root = pathlib.Path(sys.argv[1])
self_test = sys.argv[2] == "1"
workflow_dir = repo_root / ".github" / "workflows"
dependabot_file = repo_root / ".github" / "dependabot.yml"
package_script = repo_root / "scripts" / "package-release.sh"

EXPECTED_ARCHIVES = [
    "polytoken-quota-darwin-arm64.tar.gz",
    "polytoken-quota-darwin-amd64.tar.gz",
    "polytoken-quota-linux-arm64.tar.gz",
    "polytoken-quota-linux-amd64.tar.gz",
]


def triggers(data):
    # YAML 1.1 parses the bare `on:` key as boolean True.
    return data.get(True, data.get("on"))


def load(path):
    data = yaml.safe_load(path.read_text())
    if not isinstance(data, dict):
        raise SystemExit(f"{path}: expected a top-level mapping")
    return data


def steps_text(job):
    parts = []
    for step in job.get("steps") or []:
        if isinstance(step, dict):
            # `if` conditions and `env` values carry behavior-bearing policy text.
            parts.append(str(step.get("if") or ""))
            parts.extend(str(value) for value in (step.get("env") or {}).values() if value is not None)
            for key in ("run", "script"):
                value = step.get(key)
                if isinstance(value, str):
                    parts.append(value)
    return " ".join(" ".join(parts).split())


def all_steps(data):
    for job in (data.get("jobs") or {}).values():
        for step in job.get("steps") or []:
            if isinstance(step, dict):
                yield step


def uses_values(data):
    return [step.get("uses") for step in all_steps(data) if step.get("uses")]


def check_all(workflow_dir, dependabot_file, package_script, check):
    """Evaluate every policy. `check(condition, message)` records the outcome."""

    workflows = sorted(workflow_dir.glob("*.y*ml"))
    check(bool(workflows), "workflow files exist")
    names = {path.name for path in workflows}
    for required in (
        "ci.yml",
        "release.yml",
        "weekly-patch-release.yml",
        "dependabot-auto-merge.yml",
        "go-version-bump.yml",
        "property-discovery.yml",
    ):
        check(required in names, f"{required} exists")

    parsed = {path.name: load(path) for path in workflows}

    # Every action reference must be pinned to a major tag, keeping upgrades explicit.
    pinned = all(
        re.fullmatch(r"[^@\s]+@(v\d+|\d+)", use)
        for data in parsed.values()
        for use in uses_values(data)
    )
    check(pinned, "all action references are pinned to major tags")

    ci = parsed["ci.yml"]
    ci_triggers = triggers(ci)
    check(
        isinstance(ci_triggers, dict)
        and isinstance(ci_triggers.get("push"), dict)
        and list(ci_triggers["push"].get("branches") or []) == ["main"]
        and "pull_request" in ci_triggers,
        "CI runs on pushes to main and pull requests",
    )
    check(ci.get("permissions") == {"contents": "read"}, "CI declares exactly read-only contents permission")
    ci_text = " ".join(steps_text(job) for job in ci["jobs"].values())
    check(
        "go test ./... -count=1 -timeout=5m" in ci_text,
        "CI standard tests are uncached with a finite deadline",
    )
    check(
        "go test -race ./... -count=1 -timeout=10m" in ci_text,
        "CI race tests are uncached with a finite deadline",
    )
    check("go env GOVERSION" in ci_text, "CI verifies the installed Go version")
    check("go vet ./..." in ci_text and "go build ./..." in ci_text, "CI runs vet and build")
    test_job = ci["jobs"]["test"]
    test_env = test_job.get("env") or {}
    check(
        str(test_env.get("RAPID_CHECKS")) == "100"
        and str(test_env.get("RAPID_SEED")) == "1"
        and str(test_env.get("RAPID_SHRINKTIME")) == "10s",
        "CI bounds generated Rapid sampling with a fixed seed",
    )
    setup_steps = [
        step for step in all_steps(ci) if str(step.get("uses", "")).startswith("actions/setup-go@")
    ]
    check(
        any((step.get("with") or {}).get("go-version-file") == "go.mod" for step in setup_steps),
        "CI installs the go.mod-directed Go toolchain",
    )
    uploads = [step for step in all_steps(ci) if str(step.get("uses", "")).startswith("actions/upload-artifact@")]
    check(len(uploads) == 1, "CI uploads at most one artifact kind")
    if uploads:
        with_block = uploads[0].get("with") or {}
        check(
            with_block.get("path") == "**/testdata/rapid/**/*.fail"
            and str(with_block.get("retention-days")) == "7"
            and uploads[0].get("if") == "failure()",
            "CI retains only scoped synthetic Rapid failure artifacts, for seven days",
        )
    check(
        all((job.get("permissions") or ci.get("permissions")) == {"contents": "read"} for job in ci["jobs"].values()),
        "every CI job has effectively only read access",
    )
    check(
        "scripts/test-workflows.sh" in ci_text
        and "scripts/test-property-report.sh" in ci_text
        and "swiftbar/tests/run_tests.sh" in ci_text,
        "CI runs the workflow-policy, reporter, and SwiftBar fixtures",
    )

    property_wf = parsed["property-discovery.yml"]
    pd_triggers = triggers(property_wf)
    crons = [entry.get("cron") for entry in (pd_triggers.get("schedule") or []) if isinstance(entry, dict)]
    check(
        crons == ["17 6 * * 3"] and "workflow_dispatch" in pd_triggers,
        "property discovery runs Wednesday 06:17 UTC and supports manual replay",
    )
    pd_jobs = property_wf["jobs"]
    report_job = pd_jobs.get("report") or {}
    check(
        report_job.get("needs") == ["filesystem-linux", "filesystem-macos", "linux-rapid", "fuzz"],
        "the reporter waits for all discovery jobs",
    )
    check(report_job.get("permissions") == {"issues": "write"}, "only the reporter job receives issue write permission")
    report_text = steps_text(report_job)
    report_uses = [
        step.get("uses")
        for step in report_job.get("steps") or []
        if isinstance(step, dict) and step.get("uses")
    ]
    check(
        not any(
            str(use).startswith(("actions/checkout@", "actions/download-artifact@", "actions/upload-artifact@"))
            for use in report_uses
        )
        and "go test" not in report_text,
        "the reporter neither checks out nor executes repository code or artifacts",
    )
    check("refs/heads/main" in str(report_job.get("if") or ""), "the reporter requires default-branch provenance")
    check(
        any(str(use).startswith("actions/github-script@") for use in report_uses),
        "the reporter runs fixed inline JavaScript without a checkout",
    )
    for name, job in pd_jobs.items():
        if name == "report":
            continue
        check(job.get("permissions") == {"contents": "read"}, f"{name} has only read access")
        timeout = job.get("timeout-minutes")
        check(isinstance(timeout, int) and 0 < timeout <= 20, f"{name} has a finite outer deadline")
    discovery_uploads = [
        step
        for name, job in pd_jobs.items()
        if name != "report"
        for step in job.get("steps") or []
        if isinstance(step, dict) and str(step.get("uses", "")).startswith("actions/upload-artifact@")
    ]
    check(
        bool(discovery_uploads)
        and all(
            "${{ runner.temp }}" in str((step.get("with") or {}).get("path", ""))
            and "property-artifacts" in str((step.get("with") or {}).get("path", ""))
            and str((step.get("with") or {}).get("retention-days")) == "14"
            for step in discovery_uploads
        ),
        "discovery uploads stay scoped to the runner-temp property directory with bounded retention",
    )

    release = parsed["release.yml"]
    release_triggers = triggers(release)
    check(
        release_triggers.get("release") == {"types": ["published"]},
        "release runs for published GitHub releases",
    )
    dispatch_inputs = release_triggers.get("workflow_dispatch") or {}
    dispatch_inputs = dispatch_inputs.get("inputs") or {}
    check(
        isinstance(dispatch_inputs.get("tag"), dict) and dispatch_inputs["tag"].get("required") is True,
        "manual release dispatch requires a tag input",
    )
    check(
        str((release.get("concurrency") or {}).get("group", "")).startswith("release-"),
        "release concurrency is keyed per tag",
    )
    check(release.get("permissions") == {"contents": "read"}, "release defaults to read-only contents permission")
    release_jobs = release["jobs"]
    preflight = release_jobs.get("preflight") or {}
    check(preflight.get("permissions", release.get("permissions")) == {"contents": "read"}, "preflight has only read access")
    preflight_text = steps_text(preflight)
    check(
        re.search(r"\^v\?\[0-9\]", preflight_text) is not None,
        "release preflight validates strict vX.Y.Z release tags",
    )
    check("gh release view" in preflight_text, "release preflight requires an existing GitHub Release")
    build = release_jobs.get("build") or {}
    check(build.get("needs") == "preflight", "build waits for preflight")
    matrix = ((build.get("strategy") or {}).get("matrix") or {}).get("include") or []
    pairs = {(entry.get("os"), entry.get("arch")) for entry in matrix if isinstance(entry, dict)}
    check(
        pairs == {("darwin", "arm64"), ("darwin", "amd64"), ("linux", "arm64"), ("linux", "amd64")}
        and len(matrix) == 4,
        "release builds exactly the four supported OS/arch pairs",
    )
    checkout_refs = [
        (step.get("with") or {}).get("ref")
        for step in all_steps(release)
        if str(step.get("uses", "")).startswith("actions/checkout@")
    ]
    check(
        "${{ needs.preflight.outputs.tag }}" in checkout_refs,
        "release checks out the validated preflight tag",
    )
    build_text = steps_text(build)
    check("scripts/package-release.sh" in build_text, "release builds through the shared packaging script")
    check(
        "matrix.native" in build_text and "--version-check" in build_text,
        "release runs the native binary --version check only where the runner matches",
    )
    check(
        build.get("permissions", release.get("permissions")) == {"contents": "read"},
        "build has only read access",
    )
    publish = release_jobs.get("publish") or {}
    check(
        publish.get("needs") == ["preflight", "build"],
        "publish runs only after successful preflight and build",
    )
    check(publish.get("permissions") == {"contents": "write"}, "publish declares exactly contents write permission")
    publish_steps = publish.get("steps") or []
    check(
        not any(str(step.get("uses", "")).startswith("actions/checkout@") for step in publish_steps),
        "publish does not check out the repository",
    )
    publish_text = " ".join(steps_text(publish).split())
    check(
        all(archive in publish_text for archive in EXPECTED_ARCHIVES)
        and "checksums.txt" in publish_text,
        "publish validates the exact downloaded archive names",
    )
    upload_text = None
    for step in publish_steps:
        if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
            upload_text = step["run"]
    check(upload_text is not None, "publish uploads release assets")
    if upload_text is not None:
        expected_assets = set(EXPECTED_ARCHIVES) | {"checksums.txt"}
        asset_tokens = [
            token
            for token in upload_text.split()
            if token.endswith(".tar.gz") or token.endswith(".txt")
        ]
        check(
            set(asset_tokens) == expected_assets,
            "publish uploads exactly the four archives plus checksums.txt",
        )

    weekly = parsed["weekly-patch-release.yml"]
    weekly_triggers = triggers(weekly)
    weekly_crons = [entry.get("cron") for entry in (weekly_triggers.get("schedule") or []) if isinstance(entry, dict)]
    check(
        weekly_crons == ["0 9 * * 1"] and "workflow_dispatch" in weekly_triggers,
        "weekly release runs Monday 09:00 UTC and supports manual dispatch",
    )
    check(
        weekly.get("permissions") == {"contents": "write", "actions": "write"},
        "weekly release declares exactly contents and actions write permissions",
    )
    check(
        str((weekly.get("concurrency") or {}).get("group", "")) == "weekly-patch-release",
        "weekly release serializes concurrent runs",
    )
    weekly_text = " ".join(steps_text(job) for job in weekly["jobs"].values())
    check(
        "Refusing to create the first release" in weekly_text,
        "weekly release refuses to create the first release",
    )
    check(
        "--exclude-drafts" in weekly_text and "--exclude-pre-releases" in weekly_text,
        "weekly release enumerates only published stable releases",
    )
    check(
        re.search(r"\^v\[0-9\]", weekly_text) is not None,
        "weekly release selects strict stable vX.Y.Z tags",
    )
    check(
        "gh workflow run release.yml" in weekly_text and "tag=" in weekly_text,
        "weekly release dispatches the release workflow with the selected tag",
    )
    check("conflict" in weekly_text.lower(), "weekly release refuses a conflicting next tag")

    dependabot_auto = parsed["dependabot-auto-merge.yml"]
    check(
        "pull_request_target" in (triggers(dependabot_auto) or {}),
        "Dependabot auto-merge triggers on pull_request_target",
    )
    check(
        dependabot_auto.get("permissions") == {"contents": "write", "pull-requests": "write"},
        "Dependabot auto-merge declares exactly contents and pull-requests write permissions",
    )
    check(
        any(
            "dependabot[bot]" in str(dependabot_auto["jobs"][job].get("if") or "")
            or "dependabot[bot]" in str(step.get("if") or "")
            for job in dependabot_auto["jobs"]
            for step in dependabot_auto["jobs"][job].get("steps") or []
            if isinstance(step, dict)
        ),
        "Dependabot auto-merge is gated on the dependabot[bot] actor",
    )
    check(
        any(str(use).startswith("dependabot/fetch-metadata@") for use in uses_values(dependabot_auto)),
        "Dependabot auto-merge uses the metadata action",
    )
    auto_text = " ".join(steps_text(job) for job in dependabot_auto["jobs"].values())
    check(
        "version-update:semver-patch" in auto_text and "version-update:semver-minor" in auto_text,
        "Dependabot auto-merge allows only patch and minor updates",
    )
    check(
        not any(str(use).startswith("actions/checkout@") for use in uses_values(dependabot_auto)),
        "Dependabot auto-merge is metadata-only with no checkout",
    )

    bump = parsed["go-version-bump.yml"]
    check(
        bump.get("permissions") == {"contents": "write", "pull-requests": "write"},
        "Go version bump declares exactly contents and pull-requests write permissions",
    )
    bump_text = " ".join(steps_text(job) for job in bump["jobs"].values())
    check(
        "go mod edit -go=" in bump_text
        and "AGENTS.md" in bump_text
        and "README.md" in bump_text
        and "gh pr create" in bump_text
        and "gh pr merge" in bump_text,
        "Go version bump updates the directive, documented copies, and opens an auto-merged PR",
    )

    dependabot_config = yaml.safe_load(dependabot_file.read_text())
    updates = dependabot_config.get("updates") or []
    check(
        {entry.get("package-ecosystem") for entry in updates} >= {"gomod", "github-actions"}
        and all(entry.get("schedule", {}).get("interval") == "weekly" for entry in updates),
        "Dependabot proposes weekly Go module and GitHub Actions updates",
    )

    package_text = package_script.read_text()
    check(
        "-trimpath" in package_text and "-buildid=" in package_text and "CGO_ENABLED=0" in package_text,
        "release packaging preserves the deterministic Go build flags",
    )
    check(
        "--mtime='1970-01-01 00:00:00'" in package_text and "gzip -n" in package_text,
        "release packaging preserves deterministic tar metadata and gzip flags",
    )
    check(
        all(archive in package_text for archive in EXPECTED_ARCHIVES),
        "release verification covers exactly the four expected archives",
    )
    return len(parsed)


def make_recorder(prefix, entries, failures):
    def check(condition, message):
        if condition:
            entries.append(f"PASS: {prefix}{message}")
        else:
            failures.append(f"{prefix}{message}")
            entries.append(f"FAIL: {prefix}{message}")

    return check


main_entries = []
main_failures = []
workflow_count = check_all(workflow_dir, dependabot_file, package_script, make_recorder("", main_entries, main_failures))

if self_test:
    def write_workflows(target_dir, mutate):
        shutil.copytree(workflow_dir, target_dir)
        for path in sorted(pathlib.Path(target_dir).glob("*.y*ml")):
            mutate(path)

    def dump(path, data):
        path.write_text(yaml.safe_dump(data, sort_keys=False))

    def reorder_top_level(path):
        data = yaml.safe_load(path.read_text())
        reordered = {"jobs": data["jobs"]}
        for key, value in data.items():
            if key != "jobs":
                reordered[key] = value
        dump(path, reordered)

    def harmless(path):
        # Round-trip through the parser (equivalent notation), reorder top-level
        # keys, and reword step display names. None of these change parsed
        # behavior, so every check must still pass.
        data = yaml.safe_load(path.read_text())
        if path.name == "ci.yml":
            for step in data["jobs"]["test"]["steps"]:
                if isinstance(step, dict) and "name" in step:
                    step["name"] = step["name"] + " (reworded)"
                    break
        if path.name == "release.yml":
            data["jobs"]["publish"]["steps"][0]["name"] = "Fetch built archives"
        reorder_top_level(path)

    with tempfile.TemporaryDirectory() as tmp:
        harmless_dir = pathlib.Path(tmp) / "harmless"
        write_workflows(harmless_dir, harmless)
        harmless_entries = []
        harmless_failures = []
        check_all(harmless_dir, dependabot_file, package_script, make_recorder("harmless mutation: ", harmless_entries, harmless_failures))
        for line in harmless_entries:
            print(line)
        if harmless_failures:
            raise SystemExit("self-test: harmless mutations were rejected")

    def with_ci(data_mutator):
        def mutate(path):
            if path.name == "ci.yml":
                data = yaml.safe_load(path.read_text())
                data_mutator(data)
                dump(path, data)
        return mutate

    def malicious_case(name, mutate):
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / name
            write_workflows(target, mutate)
            entries = []
            failures = []
            check_all(target, dependabot_file, package_script, make_recorder(f"malicious {name}: ", entries, failures))
            if not failures:
                for line in entries:
                    print(line)
                raise SystemExit(f"self-test: malicious mutation {name} was not rejected")

    malicious_case("ci-write-permission", with_ci(lambda data: data.update(permissions={"contents": "write"})))
    malicious_case(
        "ci-extra-job-write-permission",
        with_ci(lambda data: data["jobs"]["test"].update(permissions={"contents": "read", "issues": "write"})),
    )

    def broaden_artifact(data):
        for step in data["jobs"]["test"]["steps"]:
            if isinstance(step, dict) and str(step.get("uses", "")).startswith("actions/upload-artifact@"):
                step["with"]["path"] = "**"
    malicious_case("ci-broadened-artifact-path", with_ci(broaden_artifact))

    def unbounded_tests(data):
        for step in data["jobs"]["test"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace(" -count=1 -timeout=5m", "")
    malicious_case("ci-cached-unbounded-tests", with_ci(unbounded_tests))

    def publish_checkout(path):
        if path.name == "release.yml":
            data = yaml.safe_load(path.read_text())
            data["jobs"]["publish"]["steps"].insert(0, {"name": "Check out", "uses": "actions/checkout@v7"})
            dump(path, data)
    malicious_case("publish-checkout", publish_checkout)

    def publish_extra_asset(path):
        if path.name == "release.yml":
            data = yaml.safe_load(path.read_text())
            for step in data["jobs"]["publish"]["steps"]:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace("checksums.txt", "checksums.txt SHA256SUMS-extra.txt")
            dump(path, data)
    malicious_case("publish-extra-asset", publish_extra_asset)

    def release_extra_matrix_pair(path):
        if path.name == "release.yml":
            data = yaml.safe_load(path.read_text())
            data["jobs"]["build"]["strategy"]["matrix"]["include"].append({"os": "windows", "arch": "amd64"})
            dump(path, data)
    malicious_case("release-extra-platform", release_extra_matrix_pair)

    def drop_actor_gate(path):
        if path.name == "dependabot-auto-merge.yml":
            data = yaml.safe_load(path.read_text())
            data["jobs"]["auto-merge"]["if"] = None
            dump(path, data)
    malicious_case("dependabot-actor-gate-removed", drop_actor_gate)

    def weekly_allow_drafts(path):
        if path.name == "weekly-patch-release.yml":
            data = yaml.safe_load(path.read_text())
            for job in data["jobs"].values():
                for step in job.get("steps") or []:
                    if isinstance(step, dict) and isinstance(step.get("run"), str):
                        step["run"] = step["run"].replace(" --exclude-drafts", "")
            dump(path, data)
    malicious_case("weekly-draft-releases-allowed", weekly_allow_drafts)

    print("PASS: self-test (harmless mutations accepted, malicious mutations rejected)")

for line in main_entries:
    print(line)
if main_failures:
    raise SystemExit(f"workflow policy checks failed: {len(main_failures)}")
print(f"workflow policy checks passed ({workflow_count} workflow file(s))")
PY
