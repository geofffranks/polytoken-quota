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
EXPECTED_ASSETS = set(EXPECTED_ARCHIVES) | {"checksums.txt"}
DISCOVERY_ARTIFACT_PATH = "${{ runner.temp }}/property-artifacts/"
RELEASE_UPLOAD_PATH = "polytoken-quota-${{ matrix.os }}-${{ matrix.arch }}.tar.gz"
RELEASE_TAG_PREDICATE = r"^v?[0-9]+\.[0-9]+\.[0-9]+$"
WEEKLY_TAG_FILTER = r"^v[0-9]+\.[0-9]+\.[0-9]+$"
RELEASE_CONCURRENCY_GROUP = "release-${{ inputs.tag || github.event.release.tag_name }}"
REPORT_PROVENANCE_CONDITION = (
    "always() && github.repository == 'geofffranks/polytoken-quota' && github.ref == 'refs/heads/main'"
    " && (github.event_name == 'schedule' || (github.event_name == 'workflow_dispatch'"
    " && github.ref == 'refs/heads/main'))"
    " && (needs.filesystem-linux.result == 'failure' || needs.filesystem-macos.result == 'failure'"
    " || needs.linux-rapid.result == 'failure' || needs.fuzz.result == 'failure')"
)

ALLOWED_TRIGGERS = {
    "ci.yml": {"push", "pull_request"},
    "property-discovery.yml": {"schedule", "workflow_dispatch"},
    "release.yml": {"release", "workflow_dispatch"},
    "weekly-patch-release.yml": {"schedule", "workflow_dispatch"},
    "dependabot-auto-merge.yml": {"pull_request_target"},
    "go-version-bump.yml": {"schedule", "workflow_dispatch"},
}


def triggers(data):
    # YAML 1.1 parses the bare `on:` key as boolean True.
    return data.get(True, data.get("on"))


def trigger_keys(data):
    block = triggers(data)
    return set(block.keys()) if isinstance(block, dict) else set()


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


def effective_permissions(workflow, job):
    """A job-level permissions map wins when present; otherwise the workflow default."""
    perms = job.get("permissions")
    if perms is None:
        perms = workflow.get("permissions")
    return perms


def job_matrix(job):
    """The job's declared strategy matrix, or None when it declares none."""
    strategy = job.get("strategy")
    return strategy.get("matrix") if isinstance(strategy, dict) else None


def run_steps(node):
    """Every step with a run string, under a job or an entire workflow."""
    jobs = node.get("jobs")
    if jobs is not None:
        candidates = [step for job in jobs.values() for step in job.get("steps") or []]
    else:
        candidates = node.get("steps") or []
    return [
        step
        for step in candidates
        if isinstance(step, dict) and isinstance(step.get("run"), str)
    ]


OPERATOR_CHARACTERS = "|&;<>()"
REDIRECT_CHARACTERS = "<>&|("


class LexError(ValueError):
    """A run block the lexer cannot parse. `partial` holds the logical lines
    completed before the error: bash executes those complete commands before
    reporting the syntax error, so the checks must still see them."""

    def __init__(self, message, partial):
        super().__init__(message)
        self.partial = partial


def lex_run(run):
    """Lex a run block into logical lines of (value, kind) token pairs.

    A conservative bash model, sufficient for the approved simple command
    forms; the checks reject anything this lexer cannot prove (fail closed):

    - a backslash-newline pair is removed exactly, with no space inserted,
      so a continuation inside a word joins it (bash makes `re<newline>lease`
      one word), and between words or inside double quotes it simply vanishes;
    - '...' quotes literally, "..." quotes with backslash escapes, and an
      unquoted backslash escapes the next character into the word as data;
    - an unquoted # at the start of a word begins a comment that ends at the
      physical newline, so a comment line's trailing backslash is comment
      text and cannot absorb the next executable line;
    - unquoted operators are maximal runs of operator characters, with an
      immediately preceding digit run folded in for fd-prefixed redirect
      forms (2>, 2>>); every other character is word data;
    - the kind records whether a token is a data word or a real unquoted
      operator, so quoted operator characters stay data and only unquoted
      operators can ever cut a command span.
    """
    lines = []
    line = []
    word = []
    in_word = False
    i = 0
    length = len(run)

    def finish_word():
        nonlocal in_word, word
        if in_word:
            line.append(("".join(word), "word"))
        in_word = False
        word = []

    def finish_line():
        nonlocal line
        finish_word()
        if line:
            lines.append(line)
        line = []

    while i < length:
        char = run[i]
        if char == "\\" and i + 1 < length and run[i + 1] == "\n":
            i += 2  # backslash-newline pair removed exactly, no space inserted
            continue
        if char == "\n":
            finish_line()
            i += 1
            continue
        if char in " \t":
            finish_word()
            i += 1
            continue
        if char == "#" and not in_word:
            while i < length and run[i] != "\n":
                i += 1  # a comment ends at the physical newline
            continue
        if char in OPERATOR_CHARACTERS:
            finish_word()
            start = i
            while i < length and run[i] in OPERATOR_CHARACTERS:
                i += 1
            line.append((run[start:i], "operator"))
            continue
        if char.isdigit() and not in_word:
            start = i
            while i < length and run[i].isdigit():
                i += 1
            if i < length and run[i] in "<>":
                # the digit run directly before redirect characters is an fd
                while i < length and run[i] in OPERATOR_CHARACTERS:
                    i += 1
                line.append((run[start:i], "operator"))
            else:
                word.extend(run[start:i])
                in_word = True
            continue
        if char == "'":
            in_word = True
            i += 1
            while i < length and run[i] != "'":
                word.append(run[i])
                i += 1
            if i >= length:
                raise LexError("unterminated single quote", lines)
            i += 1
            continue
        if char == '"':
            in_word = True
            i += 1
            closed = False
            while i < length:
                inner = run[i]
                if inner == "\\" and i + 1 < length and run[i + 1] == "\n":
                    i += 2
                    continue
                if inner == "\\" and i + 1 < length and run[i + 1] in '"\\$`':
                    word.append(run[i + 1])
                    i += 2
                    continue
                if inner == '"':
                    closed = True
                    i += 1
                    break
                word.append(inner)
                i += 1
            if not closed:
                raise LexError("unterminated double quote", lines)
            continue
        if char == "\\":
            if i + 1 >= length:
                raise LexError("trailing backslash", lines)
            word.append(run[i + 1])  # escaped character is literal word data
            in_word = True
            i += 2
            continue
        word.append(char)
        in_word = True
        i += 1
    finish_line()
    return lines


def is_redirect_operator(value):
    """True for an operator token that performs a redirection, of any spelling:
    optional fd digits, then a nonempty run of redirect operator characters
    containing < or >. A kind test, not a value list."""
    body = value.lstrip("0123456789")
    if not body or not all(char in REDIRECT_CHARACTERS for char in body):
        return False
    return "<" in body or ">" in body


def simple_commands(line):
    """Split a lexed logical line into its simple commands, one per
    non-redirection operator, each as (argv, redirects).

    argv holds the command's word tokens in order — the words bash would
    use as the command name and its arguments — with redirection targets
    excluded. redirects holds the value of every redirection operator in
    the command, wherever it is placed: leading, interposed, or trailing.
    A redirection operator does not end a simple command (matching bash),
    so a command cannot hide past one, and the word after a redirection
    operator is that redirection's target, not a command word.
    """
    commands = []
    argv = []
    redirects = []
    index = 0
    while index < len(line):
        value, kind = line[index]
        if kind == "operator" and is_redirect_operator(value):
            redirects.append(value)
            index += 1
            if index < len(line) and line[index][1] == "word":
                index += 1  # the target belongs to the redirection, not argv
            continue
        if kind == "operator":
            if argv or redirects:
                commands.append((argv, redirects))
            argv = []
            redirects = []
            index += 1
            continue
        argv.append(line[index])
        index += 1
    if argv or redirects:
        commands.append((argv, redirects))
    return commands


def words_in_order(needles, values):
    """True when every needle occurs in values in order, other tokens allowed
    between them: an in-order, non-contiguous subsequence by exact value."""
    cursor = 0
    for needle in needles:
        while cursor < len(values) and values[cursor] != needle:
            cursor += 1
        if cursor == len(values):
            return False
        cursor += 1
    return True


def classified_occurrences(line, words):
    """The occurrences of the command word sequence in one lexed line.

    An occurrence is a simple command whose argv begins with the command
    words (dequoted values, quoting transparent): the head of the command
    after any leading redirections — never an arbitrary argv subsequence,
    since `echo gh release upload ...` names the command without running
    it. When the words appear away from the head instead, the form is not
    confidently classifiable (an `echo` diagnostic, or a shell keyword
    such as `then` before the command), so it yields one unclassifiable
    occurrence (`None`) and fails closed. A word token whose dequoted
    value contains the whole command phrase is unclassifiable too, and so
    is a command whose dequoted word stream contains it without matching
    it as a word sequence: a real command's words are separate tokens,
    while a phrase nested in a string (`bash -c 'gh release upload ...'`)
    or a backtick substitution — whose backtick characters corrupt the
    edge command words — is outside the lexer's model. That holds whether
    the phrase forms its own simple command or rides in the arguments of
    a head-matched one: there the containment is tested both within each
    argument value and across the joined argument stream, so a
    substitution with internal whitespace — which splits its words into
    separate tokens — fails closed as `None` too. A simple command that
    instead carries the subcommand words adjacent in an unrecognized
    form (`gh -R owner/repo release upload ...`, where a global option
    breaks the contiguous word match) also yields one unclassifiable
    occurrence — and so does a literal gh command carrying the group and
    leaf in order despite intervening tokens (`gh release -R owner/repo
    upload ...`, an inherited option placed after the group) — so no
    literal-word invocation escapes the exactly-once count as absent.
    """
    phrase = " ".join(words)
    subwords = words[1:]
    found = []
    for argv, redirects in simple_commands(line):
        values = [value for value, kind in argv]
        if values[: len(words)] == words:
            arguments = values[len(words) :]
            if any(phrase in value for value in arguments) or phrase in " ".join(arguments):
                found.append(None)
            else:
                found.append((arguments, redirects))
        elif any(
            values[start : start + len(words)] == words
            for start in range(1, len(values) - len(words) + 1)
        ):
            found.append(None)
        elif phrase in " ".join(values):
            found.append(None)
        # gh accepts global options between the command name and its
        # subcommand (`gh -R owner/repo release upload ...`), which breaks
        # every match form above; a simple command still carrying the
        # subcommand words adjacent is a real invocation in an unrecognized
        # form and fails closed rather than escaping the count.
        elif any(
            values[start : start + len(subwords)] == subwords
            for start in range(len(values) - len(subwords) + 1)
        ):
            found.append(None)
        # gh also accepts inherited options after the group (`gh release -R
        # owner/repo upload ...`), leaving the group and leaf in order but no
        # longer adjacent, so the fallback above sees nothing and the
        # invocation would escape the exactly-once count as absent. A literal
        # gh command carrying the group and leaf in order despite intervening
        # tokens is conservatively ambiguous to this model, so it fails closed
        # as one unclassifiable occurrence; exact token equality keeps
        # unrelated forms (a different leaf, or an operand like `release.yml`)
        # out of the match.
        elif values and values[0] == words[0] and words_in_order(subwords, values[1:]):
            found.append(None)
    return found


def command_occurrences(node, command):
    """Every occurrence of the command word sequence across all run blocks.

    Counting and classification share this one token stream. Each
    occurrence is returned as (arguments, redirects) for its simple
    command: `arguments` holds the dequoted argument values in order after
    the command words, and `redirects` holds every redirection operator
    value in that command, wherever placed — so the exactly-once checks
    can require the sole occurrence to classify into the supported form,
    and no redirection of any placement escapes the classification.
    A run block the lexer cannot parse contributes the occurrences of the
    logical lines completed before the error — bash runs those complete
    commands before reporting the syntax error — plus one unclassifiable
    occurrence (`None`) for the unparseable remainder, failing closed.
    """
    words = command.split()
    occurrences = []
    for step in run_steps(node):
        try:
            lines = lex_run(step["run"])
        except LexError as error:
            for line in error.partial:
                occurrences.extend(classified_occurrences(line, words))
            occurrences.append(None)
            continue
        for line in lines:
            occurrences.extend(classified_occurrences(line, words))
    return occurrences


def action_ref(step):
    """The owner/repository part of a step's action reference, case-normalized."""
    return str(step.get("uses", "")).split("@")[0].lower()


UPLOAD_OPTIONS_WITH_VALUE = {"--repo"}
UPLOAD_FLAGS = {"--clobber"}


def upload_asset_operands(tokens):
    """Consume the tag operand and known upload options; return the remaining operands."""
    if not tokens or tokens[0].startswith("-"):
        return None
    operands = []
    index = 1
    while index < len(tokens):
        token = tokens[index]
        if token in UPLOAD_OPTIONS_WITH_VALUE:
            index += 2
        elif token in UPLOAD_FLAGS:
            index += 1
        else:
            operands.append(token)
            index += 1
    return operands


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

    # Event triggers must be exactly the allowed set for each workflow, so no
    # write-capable workflow gains an unreviewed trigger surface.
    for name, allowed in ALLOWED_TRIGGERS.items():
        if name in parsed:
            check(
                trigger_keys(parsed[name]) == allowed,
                f"{name} has exactly the allowed event triggers",
            )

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
        step for step in all_steps(ci) if action_ref(step) == "actions/setup-go"
    ]
    check(
        any((step.get("with") or {}).get("go-version-file") == "go.mod" for step in setup_steps),
        "CI installs the go.mod-directed Go toolchain",
    )
    uploads = [step for step in all_steps(ci) if action_ref(step) == "actions/upload-artifact"]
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
        all(effective_permissions(ci, job) == {"contents": "read"} for job in ci["jobs"].values()),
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
    check(
        property_wf.get("permissions") == {"contents": "read"},
        "property discovery defaults to read-only contents permission",
    )
    pd_jobs = property_wf["jobs"]
    report_job = pd_jobs.get("report") or {}
    check(
        report_job.get("needs") == ["filesystem-linux", "filesystem-macos", "linux-rapid", "fuzz"],
        "the reporter waits for all discovery jobs",
    )
    check(report_job.get("permissions") == {"issues": "write"}, "only the reporter job receives issue write permission")
    # The reporter's trusted execution surface is exactly one fixed inline
    # github-script step: no checkout, no shell execution, no extra actions.
    report_steps = [step for step in report_job.get("steps") or [] if isinstance(step, dict)]
    check(
        len(report_steps) == 1
        and action_ref(report_steps[0]) == "actions/github-script"
        and "run" not in report_steps[0],
        "the reporter is a single fixed github-script step without checkout or shell execution",
    )
    script_text = str((report_steps[0].get("with") or {}).get("script") or "") if report_steps else ""
    check(
        re.search(r"issues\.update\(|\.rest\.repos\.|createOrUpdateFileContents|git ", script_text) is None,
        "the reporter script never edits issue bodies or repository content",
    )
    report_if = " ".join(str(report_job.get("if") or "").split())
    check(
        report_if == REPORT_PROVENANCE_CONDITION,
        "the reporter provenance gate is exactly the approved condition, including always() and the && conjunctions",
    )
    for name, job in pd_jobs.items():
        if name == "report":
            continue
        check(effective_permissions(property_wf, job) == {"contents": "read"}, f"{name} has only read access")
        timeout = job.get("timeout-minutes")
        check(isinstance(timeout, int) and 0 < timeout <= 20, f"{name} has a finite outer deadline")
    discovery_uploads = [
        step
        for name, job in pd_jobs.items()
        if name != "report"
        for step in job.get("steps") or []
        if isinstance(step, dict) and action_ref(step) == "actions/upload-artifact"
    ]
    check(
        bool(discovery_uploads)
        and all(
            (step.get("with") or {}).get("path") == DISCOVERY_ARTIFACT_PATH
            and str((step.get("with") or {}).get("retention-days")) == "14"
            for step in discovery_uploads
        ),
        "every discovery upload artifact path is exactly the scoped runner-temp property directory with bounded retention",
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
        str((release.get("concurrency") or {}).get("group", "")) == RELEASE_CONCURRENCY_GROUP,
        "release concurrency is keyed by the selected tag",
    )
    check(release.get("permissions") == {"contents": "read"}, "release defaults to read-only contents permission")
    release_jobs = release["jobs"]
    preflight = release_jobs.get("preflight") or {}
    check(effective_permissions(release, preflight) == {"contents": "read"}, "preflight has only read access")
    preflight_text = steps_text(preflight)
    check(
        RELEASE_TAG_PREDICATE in preflight_text,
        "release preflight validates the complete anchored vX.Y.Z tag predicate",
    )
    check("gh release view" in preflight_text, "release preflight requires an existing GitHub Release")
    build = release_jobs.get("build") or {}
    check(build.get("needs") == "preflight", "build waits for preflight")
    matrix_obj = ((build.get("strategy") or {}).get("matrix") or {})
    matrix = matrix_obj.get("include") or []
    pairs = {(entry.get("os"), entry.get("arch")) for entry in matrix if isinstance(entry, dict)}
    check(
        pairs == {("darwin", "arm64"), ("darwin", "amd64"), ("linux", "arm64"), ("linux", "amd64")}
        and len(matrix) == 4,
        "release builds exactly the four supported OS/arch pairs",
    )
    check(
        set(matrix_obj.keys()) == {"include"},
        "the release build matrix is include-only with no sibling expansion axes",
    )
    checkout_refs = [
        (step.get("with") or {}).get("ref")
        for step in all_steps(release)
        if action_ref(step) == "actions/checkout"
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
    check(effective_permissions(release, build) == {"contents": "read"}, "build has only read access")
    artifact_uploads = [
        (name, step)
        for name, job in release_jobs.items()
        for step in job.get("steps") or []
        if isinstance(step, dict) and action_ref(step) == "actions/upload-artifact"
    ]
    check(
        len(artifact_uploads) == 1
        and artifact_uploads[0][0] == "build"
        and (artifact_uploads[0][1].get("with") or {}).get("path") == RELEASE_UPLOAD_PATH
        and (artifact_uploads[0][1].get("with") or {}).get("if-no-files-found") == "error",
        "the release workflow uploads exactly one artifact: the build step at the exact per-matrix path",
    )
    publish = release_jobs.get("publish") or {}
    check(
        publish.get("needs") == ["preflight", "build"],
        "publish runs only after successful preflight and build",
    )
    check(publish.get("permissions") == {"contents": "write"}, "publish declares exactly contents write permission")
    # run_steps visits each step definition once, so a strategy matrix on the
    # publish job would run the sole checked upload once per matrix entry at
    # runtime while the checker still counts a single source occurrence; the
    # upload is single-shot, so no matrix may be declared here.
    check(
        job_matrix(publish) is None,
        "the publish job does not expand across a matrix",
    )
    for name, job in release_jobs.items():
        expected = {"contents": "write"} if name == "publish" else {"contents": "read"}
        check(
            effective_permissions(release, job) == expected,
            f"release job {name} has effectively only {'contents write' if name == 'publish' else 'read'} permissions",
        )
    publish_steps = publish.get("steps") or []
    check(
        not any(action_ref(step) == "actions/checkout" for step in publish_steps),
        "publish does not check out the repository",
    )
    publish_text = " ".join(steps_text(publish).split())
    check(
        all(archive in publish_text for archive in EXPECTED_ARCHIVES)
        and "checksums.txt" in publish_text,
        "publish validates the exact downloaded archive names",
    )
    # Each literal gh release upload occurrence must be the sole one and must
    # parse into the approved form: exactly the five expected assets as the
    # remaining operands once the tag and known options are consumed, so
    # extensionless, path-qualified, or duplicated extras cannot hide.
    # Counting and classification share one token stream, so a quoted,
    # continued, or conditional spelling cannot slip past either half of the
    # exactly-once comparison.
    release_upload_occurrences = command_occurrences(release, "gh release upload")
    publish_upload_occurrences = command_occurrences(publish, "gh release upload")
    check(
        len(release_upload_occurrences) == 1
        and len(publish_upload_occurrences) == 1
        and publish_upload_occurrences[0] is not None,
        "only the publish job uploads release assets, as a single parseable invocation",
    )
    if len(publish_upload_occurrences) == 1 and publish_upload_occurrences[0] is not None:
        arguments, redirects = publish_upload_occurrences[0]
        # The approved upload form contains no redirection, so any
        # redirection in its simple command — of any spelling, and wherever
        # placed: leading, interposed, or trailing — is rejected outright,
        # since one would otherwise let trailing operands hide past a
        # classification boundary.
        check(
            not redirects,
            "the publish upload invocation uses no shell redirections",
        )
        operands = upload_asset_operands(arguments)
        check(
            operands is not None and sorted(operands) == sorted(EXPECTED_ASSETS),
            "the publish upload lists exactly the four archives plus checksums.txt as operands",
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
        all(
            effective_permissions(weekly, job) == {"contents": "write", "actions": "write"}
            for job in weekly["jobs"].values()
        ),
        "every weekly release job has effectively only contents and actions write access",
    )
    # The same runtime-versus-source accounting applies to the weekly jobs: a
    # matrix would multiply the sole checked enumeration without adding
    # source occurrences, so no weekly job may expand across a matrix.
    check(
        all(job_matrix(job) is None for job in weekly["jobs"].values()),
        "weekly release jobs do not expand across a matrix",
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
    # The enumeration command is counted and classified from the same token
    # stream as the upload: exactly one occurrence, and that sole occurrence
    # must classify into the supported form. Flags are checked only among the
    # actual option arguments — redirection operators and their targets are
    # filenames for the shell, not options to gh — and a disabled exclusion
    # (--exclude-drafts=false) cannot pass.
    list_occurrences = command_occurrences(weekly, "gh release list")
    check(
        len(list_occurrences) == 1 and list_occurrences[0] is not None,
        "weekly release enumerates GitHub releases exactly once",
    )
    if len(list_occurrences) == 1 and list_occurrences[0] is not None:
        arguments, _ = list_occurrences[0]
        check(
            "--exclude-drafts" in arguments
            and "--exclude-pre-releases" in arguments
            and not any(
                value.startswith("--exclude-drafts=") or value.startswith("--exclude-pre-releases=")
                for value in arguments
            ),
            "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
        )
    check(
        WEEKLY_TAG_FILTER in weekly_text,
        "weekly release selects stable vX.Y.Z tags with the complete anchored filter",
    )
    check(
        "gh workflow run release.yml" in weekly_text and "tag=" in weekly_text,
        "weekly release dispatches the release workflow with the selected tag",
    )
    check("conflict" in weekly_text.lower(), "weekly release refuses a conflicting next tag")

    dependabot_auto = parsed["dependabot-auto-merge.yml"]
    check(
        triggers(dependabot_auto) is not None and trigger_keys(dependabot_auto) == {"pull_request_target"},
        "Dependabot auto-merge triggers only on pull_request_target",
    )
    check(
        dependabot_auto.get("permissions") == {"contents": "write", "pull-requests": "write"},
        "Dependabot auto-merge declares exactly contents and pull-requests write permissions",
    )
    check(
        all(
            effective_permissions(dependabot_auto, job) == {"contents": "write", "pull-requests": "write"}
            for job in dependabot_auto["jobs"].values()
        ),
        "every Dependabot auto-merge job has effectively only contents and pull-requests write access",
    )
    merge_job_names = [name for name, job in dependabot_auto["jobs"].items() if "gh pr merge" in steps_text(job)]
    check(len(merge_job_names) == 1, "exactly one Dependabot auto-merge job performs the privileged merge")
    if merge_job_names:
        gated_job = dependabot_auto["jobs"][merge_job_names[0]]
        check(
            str(gated_job.get("if") or "") == "github.actor == 'dependabot[bot]'",
            "the privileged merge job is gated on the dependabot[bot] actor with the intended comparison direction",
        )
    check(
        any(action_ref(step) == "dependabot/fetch-metadata" for step in all_steps(dependabot_auto)),
        "Dependabot auto-merge uses the metadata action",
    )
    auto_text = " ".join(steps_text(job) for job in dependabot_auto["jobs"].values())
    check(
        "version-update:semver-patch" in auto_text and "version-update:semver-minor" in auto_text,
        "Dependabot auto-merge allows only patch and minor updates",
    )
    check(
        not any(action_ref(step) == "actions/checkout" for step in all_steps(dependabot_auto)),
        "Dependabot auto-merge is metadata-only with no checkout",
    )

    bump = parsed["go-version-bump.yml"]
    check(
        bump.get("permissions") == {"contents": "write", "pull-requests": "write"},
        "Go version bump declares exactly contents and pull-requests write permissions",
    )
    check(
        all(
            effective_permissions(bump, job) == {"contents": "write", "pull-requests": "write"}
            for job in bump["jobs"].values()
        ),
        "every Go version bump job has effectively only contents and pull-requests write access",
    )
    bump_triggers = triggers(bump)
    bump_crons = [entry.get("cron") for entry in (bump_triggers.get("schedule") or []) if isinstance(entry, dict)]
    check(
        bump_crons == ["0 10 * * 1"] and "workflow_dispatch" in bump_triggers,
        "Go version bump runs Monday 10:00 UTC and supports manual dispatch",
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

    def reorder_top_level_data(data):
        reordered = {"jobs": data["jobs"]}
        for key, value in data.items():
            if key != "jobs":
                reordered[key] = value
        return reordered

    def harmless(path):
        # Round-trip through the parser (equivalent notation), reorder top-level
        # keys in memory, and reword step display names. The mutations are all
        # applied to the same parsed data before a single write, so the file on
        # disk really carries every harmless change before the checks run.
        data = yaml.safe_load(path.read_text())
        if path.name == "ci.yml":
            for step in data["jobs"]["test"]["steps"]:
                if isinstance(step, dict) and "name" in step:
                    step["name"] = step["name"] + " (reworded)"
                    break
        if path.name == "release.yml":
            data["jobs"]["publish"]["steps"][0]["name"] = "Fetch built archives"
        if path.name == "weekly-patch-release.yml":
            # Quoting a command word is transparent to bash: the enumeration
            # must still be counted and classified from the dequoted tokens,
            # so this spelling alone keeps passing (the old raw-phrase
            # counting rejected it while classification accepted it).
            for job in data["jobs"].values():
                for step in job.get("steps") or []:
                    if isinstance(step, dict) and isinstance(step.get("run"), str):
                        step["run"] = step["run"].replace("gh release list", "gh 'release' list")
        data = reorder_top_level_data(data)
        dump(path, data)

    with tempfile.TemporaryDirectory() as tmp:
        harmless_dir = pathlib.Path(tmp) / "harmless"
        write_workflows(harmless_dir, harmless)
        # Prove the harness actually applied the harmless mutations it claims
        # to exercise: the reworded names and reordered top-level key survive
        # on disk before the checks evaluate them.
        harmless_ci = (harmless_dir / "ci.yml").read_text()
        harmless_release = (harmless_dir / "release.yml").read_text()
        if "(reworded)" not in harmless_ci or "Fetch built archives" not in harmless_release:
            raise SystemExit("self-test: harmless step-title mutations were not actually applied")
        if not harmless_ci.startswith("jobs:") or not harmless_release.startswith("jobs:"):
            raise SystemExit("self-test: harmless top-level key reorder was not actually applied")
        if "gh 'release' list" not in (harmless_dir / "weekly-patch-release.yml").read_text():
            raise SystemExit("self-test: harmless quoted-word enumeration mutation was not actually applied")
        harmless_entries = []
        harmless_failures = []
        check_all(harmless_dir, dependabot_file, package_script, make_recorder("harmless mutation: ", harmless_entries, harmless_failures))
        for line in harmless_entries:
            print(line)
        if harmless_failures:
            raise SystemExit("self-test: harmless mutations were rejected")

    # Inert word/token-level checks for the classification rules: the lexer
    # and classifier run on synthetic token lines in memory only — no
    # workflow bypass fixture is constructed here, and the retained mutation
    # suites above and below are replayed unchanged.
    def occurrence_kinds(words, values):
        line = [(value, "word") for value in values]
        return [
            "unclassifiable" if occurrence is None else "classified"
            for occurrence in classified_occurrences(line, words)
        ]

    def expect_token(condition, name):
        if not condition:
            raise SystemExit(f"self-test: inert token-level check failed: {name}")

    upload_words = ["gh", "release", "upload"]
    list_words = ["gh", "release", "list"]

    expect_token(
        occurrence_kinds(upload_words, upload_words + ["$TAG", "a.tar.gz", "--repo", "owner/repo", "--clobber"])
        == ["classified"],
        "the plain sanctioned upload form classifies",
    )
    expect_token(
        occurrence_kinds(list_words, list_words + ["--repo", "owner/repo", "--exclude-drafts", "--exclude-pre-releases"])
        == ["classified"],
        "the plain sanctioned enumeration form classifies",
    )
    expect_token(
        occurrence_kinds(upload_words, upload_words + ['bash -c "gh release upload x"']) == ["unclassifiable"],
        "a nested phrase inside one argument fails the head-matched line closed",
    )
    expect_token(
        occurrence_kinds(upload_words, ["echo"] + upload_words + ["$TAG"]) == ["unclassifiable"],
        "the command words away from the argv head fail closed",
    )
    expect_token(
        occurrence_kinds(upload_words, upload_words + ["$TAG", "`gh", "release", "upload`", "--repo", "owner/repo"])
        == ["unclassifiable"],
        "a head-matched upload carrying the phrase split across tokens fails closed",
    )
    expect_token(
        occurrence_kinds(list_words, list_words + ["--exclude-drafts", "`gh", "release", "list`"])
        == ["unclassifiable"],
        "a head-matched enumeration carrying the phrase split across tokens fails closed",
    )
    expect_token(
        occurrence_kinds(upload_words, ["gh", "-R", "some/repo", "release", "upload", "f"]) == ["unclassifiable"],
        "an unrecognized upload form with a global option fails closed",
    )
    expect_token(
        occurrence_kinds(list_words, ["gh", "-R", "some/repo", "release", "list", "--limit", "1"])
        == ["unclassifiable"],
        "an unrecognized enumeration form with a global option fails closed",
    )
    expect_token(
        occurrence_kinds(upload_words, ["gh", "release", "-R", "some/repo", "upload", "f"])
        == ["unclassifiable"],
        "an upload with an option between the group and leaf fails closed",
    )
    expect_token(
        occurrence_kinds(list_words, ["gh", "release", "--repo", "some/repo", "list", "--limit", "1"])
        == ["unclassifiable"],
        "an enumeration with an option between the group and leaf fails closed",
    )
    expect_token(
        occurrence_kinds(upload_words, ["gh", "release", "view", "upload", "$tag"]) == ["unclassifiable"],
        "an in-order group and leaf across other words stays conservatively unclassifiable",
    )
    expect_token(
        occurrence_kinds(upload_words, ["gh", "release", "view", "$tag", "--repo", "owner/repo"]) == [],
        "a different gh subcommand adds no occurrence",
    )
    expect_token(
        occurrence_kinds(list_words, ["gh", "workflow", "run", "release.yml", "-f", "tag=v1.2.3"]) == [],
        "unrelated command text adds no occurrence",
    )
    expect_token(
        job_matrix({"strategy": {"matrix": {"include": []}}}) is not None,
        "a declared strategy matrix is seen",
    )
    expect_token(
        job_matrix({}) is None
        and job_matrix({"strategy": {}}) is None
        and job_matrix({"strategy": "ubuntu-latest"}) is None,
        "a missing, empty, or non-mapping strategy declares no matrix",
    )
    real_publish = yaml.safe_load((workflow_dir / "release.yml").read_text())["jobs"]["publish"]
    expect_token(job_matrix(real_publish) is None, "the release publish job declares no matrix")

    print("PASS: inert token-level classification checks")

    def with_ci(data_mutator):
        def mutate(path):
            if path.name == "ci.yml":
                data = yaml.safe_load(path.read_text())
                data_mutator(data)
                dump(path, data)
        return mutate

    def when(name, data_mutator):
        def mutate(path):
            if path.name == name:
                data = yaml.safe_load(path.read_text())
                data_mutator(data)
                dump(path, data)
        return mutate

    cases_run = []

    def malicious_case(name, mutate, expected_message):
        # Each mutation must be rejected with its intended check message, so a
        # future checker change cannot silently break fixture isolation.
        cases_run.append(name)
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / name
            write_workflows(target, mutate)
            entries = []
            failures = []
            check_all(target, dependabot_file, package_script, make_recorder(f"malicious {name}: ", entries, failures))
            if not any(expected_message in failure for failure in failures):
                for line in entries:
                    print(line)
                for failure in failures:
                    print(f"malicious {name}: rejected by: {failure}")
                raise SystemExit(
                    f"self-test: malicious mutation {name} was not rejected with its intended check message: {expected_message}"
                )

    malicious_case(
        "ci-write-permission",
        with_ci(lambda data: data.update(permissions={"contents": "write"})),
        "CI declares exactly read-only contents permission",
    )
    malicious_case(
        "ci-extra-job-write-permission",
        with_ci(lambda data: data["jobs"]["test"].update(permissions={"contents": "read", "issues": "write"})),
        "every CI job has effectively only read access",
    )

    def broaden_artifact(data):
        for step in data["jobs"]["test"]["steps"]:
            if isinstance(step, dict) and str(step.get("uses", "")).startswith("actions/upload-artifact@"):
                step["with"]["path"] = "**"
    malicious_case(
        "ci-broadened-artifact-path",
        with_ci(broaden_artifact),
        "CI retains only scoped synthetic Rapid failure artifacts, for seven days",
    )

    def unbounded_tests(data):
        for step in data["jobs"]["test"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace(" -count=1 -timeout=5m", "")
    malicious_case(
        "ci-cached-unbounded-tests",
        with_ci(unbounded_tests),
        "CI standard tests are uncached with a finite deadline",
    )

    malicious_case(
        "publish-checkout",
        when("release.yml", lambda data: data["jobs"]["publish"]["steps"].insert(0, {"name": "Check out", "uses": "actions/checkout@v7"})),
        "publish does not check out the repository",
    )

    def publish_extra_asset(data):
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace("checksums.txt", "checksums.txt SHA256SUMS-extra.txt")
    malicious_case(
        "publish-extra-asset",
        when("release.yml", publish_extra_asset),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def publish_extra_extension_asset(data):
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace("--clobber", "manifest.json --clobber")
    malicious_case(
        "publish-extra-extension-asset",
        when("release.yml", publish_extra_extension_asset),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def release_extra_matrix_pair(data):
        data["jobs"]["build"]["strategy"]["matrix"]["include"].append({"os": "windows", "arch": "amd64"})
    malicious_case(
        "release-extra-platform",
        when("release.yml", release_extra_matrix_pair),
        "release builds exactly the four supported OS/arch pairs",
    )

    def release_sibling_matrix_axis(data):
        data["jobs"]["build"]["strategy"]["matrix"]["os"] = ["windows"]
    malicious_case(
        "release-sibling-matrix-axis",
        when("release.yml", release_sibling_matrix_axis),
        "the release build matrix is include-only with no sibling expansion axes",
    )

    malicious_case(
        "release-constant-concurrency",
        when("release.yml", lambda data: data["concurrency"].update(group="release-all")),
        "release concurrency is keyed by the selected tag",
    )

    def release_unanchored_tag(data):
        for step in data["jobs"]["preflight"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace(RELEASE_TAG_PREDICATE, "^v")
    malicious_case(
        "release-unanchored-tag-predicate",
        when("release.yml", release_unanchored_tag),
        "release preflight validates the complete anchored vX.Y.Z tag predicate",
    )

    def release_broadened_upload(data):
        for step in data["jobs"]["build"]["steps"]:
            if isinstance(step, dict) and str(step.get("uses", "")).startswith("actions/upload-artifact@"):
                step["with"]["path"] = "."
    malicious_case(
        "release-broadened-upload-path",
        when("release.yml", release_broadened_upload),
        "the release workflow uploads exactly one artifact: the build step at the exact per-matrix path",
    )

    def reporter_or_conjunction(data):
        data["jobs"]["report"]["if"] = str(data["jobs"]["report"]["if"]).replace(
            "geofffranks/polytoken-quota' && github.ref",
            "geofffranks/polytoken-quota' || github.ref",
        )
    malicious_case(
        "reporter-or-provenance-conjunction",
        when("property-discovery.yml", reporter_or_conjunction),
        "the reporter provenance gate is exactly the approved condition, including always() and the && conjunctions",
    )

    def release_fourth_job_write_override(data):
        data["jobs"]["attest"] = {
            "needs": "build",
            "permissions": {"contents": "write"},
            "steps": [{"name": "Attest", "run": "echo attest"}],
        }
    malicious_case(
        "release-fourth-job-write-override",
        when("release.yml", release_fourth_job_write_override),
        "release job attest has effectively only read permissions",
    )

    def release_publish_artifact_upload(data):
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Also upload the downloaded archives",
                "uses": "actions/upload-artifact@v7",
                "with": {"name": "downloaded-archives", "path": "."},
            }
        )
    malicious_case(
        "release-second-job-artifact-upload",
        when("release.yml", release_publish_artifact_upload),
        "the release workflow uploads exactly one artifact: the build step at the exact per-matrix path",
    )

    def publish_extensionless_extra_operand(data):
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace("checksums.txt \\\n", "checksums.txt LICENSE \\\n")
    malicious_case(
        "publish-extensionless-extra-operand",
        when("release.yml", publish_extensionless_extra_operand),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def publish_path_qualified_extra_operand(data):
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace("checksums.txt \\\n", "checksums.txt dist/manifest.json \\\n")
    malicious_case(
        "publish-path-qualified-extra-operand",
        when("release.yml", publish_path_qualified_extra_operand),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def publish_duplicate_checksums_operand(data):
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str):
                step["run"] = step["run"].replace("checksums.txt \\\n", "checksums.txt checksums.txt \\\n")
    malicious_case(
        "publish-duplicate-checksums-operand",
        when("release.yml", publish_duplicate_checksums_operand),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def publish_redirect_trailing_operand(data):
        # A redirection consumes its target but does not end the command, so a
        # trailing operand could otherwise hide past the span boundary; the
        # approved upload form uses no redirections and is rejected outright.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace(
                    '--repo "$GITHUB_REPOSITORY" --clobber',
                    '--repo "$GITHUB_REPOSITORY" --clobber > /dev/null SHA256SUMS-extra.txt',
                )
    malicious_case(
        "publish-redirect-trailing-operand",
        when("release.yml", publish_redirect_trailing_operand),
        "the publish upload invocation uses no shell redirections",
    )

    def publish_quoted_pipe_extra_operand(data):
        # A quoted pipe is data to bash, not a boundary: the extra operand
        # after it must stay inside the checked span instead of vanishing
        # past a false operator cut.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace(
                    '--repo "$GITHUB_REPOSITORY" --clobber',
                    '--repo "$GITHUB_REPOSITORY" "|" SHA256SUMS-extra.txt --clobber',
                )
    malicious_case(
        "publish-quoted-pipe-extra-operand",
        when("release.yml", publish_quoted_pipe_extra_operand),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def publish_clobber_hash_note(data):
        # A # only starts a comment at the start of a word; mid-word it is a
        # literal character, so this unknown-flag spelling cannot pass as
        # the approved --clobber.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace("--clobber", "--clobber#note")
    malicious_case(
        "publish-clobber-hash-note",
        when("release.yml", publish_clobber_hash_note),
        "the publish upload lists exactly the four archives plus checksums.txt as operands",
    )

    def publish_amp_redirect_trailing_operand(data):
        # &> redirects stdout and stderr: a redirection of any spelling is
        # rejected in the upload form, so the trailing operand cannot hide
        # past an unrecognized operator spelling.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace(
                    '--repo "$GITHUB_REPOSITORY" --clobber',
                    '--repo "$GITHUB_REPOSITORY" --clobber &> /dev/null SHA256SUMS-extra.txt',
                )
    malicious_case(
        "publish-amp-redirect-trailing-operand",
        when("release.yml", publish_amp_redirect_trailing_operand),
        "the publish upload invocation uses no shell redirections",
    )

    def publish_conditional_upload(data):
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"] + (
                    'if test -f notes.txt; then gh release upload "$TAG" notes.txt'
                    ' --repo "$GITHUB_REPOSITORY" --clobber; fi\n'
                )
    malicious_case(
        "publish-conditional-upload",
        when("release.yml", publish_conditional_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_echo_only_upload(data):
        # A diagnostic echo names the upload command without running it: the
        # words sit away from the argv head, so the step yields an
        # unclassifiable occurrence and the publish job has no parseable
        # upload that could satisfy the exactly-once check.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace("gh release upload", "echo gh release upload")
    malicious_case(
        "publish-echo-only-upload",
        when("release.yml", publish_echo_only_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_echo_diagnostic_upload(data):
        # A diagnostic echo alongside the real upload is not confidently
        # classifiable either: it must break the exactly-once comparison
        # instead of passing as a second unparsed command.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Announce the upload",
                "run": "echo gh release upload \"$TAG\" notes.txt\n",
            }
        )
    malicious_case(
        "publish-echo-diagnostic-upload",
        when("release.yml", publish_echo_diagnostic_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_nested_string_upload(data):
        # A second upload hidden in a single-quoted bash -c string dequotes
        # to one word token, so no command-word sequence test can see it:
        # phrase containment must fail the line closed as an unclassifiable
        # occurrence instead of leaving the exactly-once count untouched.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": "bash -c 'gh release upload \"$TAG\" notes.txt'\n",
            }
        )
    malicious_case(
        "publish-nested-string-upload",
        when("release.yml", publish_nested_string_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_backtick_substitution_upload(data):
        # A backtick substitution is plain word data to the lexer, so the
        # phrase's edge words carry backtick characters and no command-word
        # sequence matches. Containment across the dequoted words must fail
        # this second upload closed too.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": '`gh release upload "$TAG" notes.txt`\n',
            }
        )
    malicious_case(
        "publish-backtick-substitution-upload",
        when("release.yml", publish_backtick_substitution_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_leading_redirect_upload(data):
        # A redirection before the executable is part of the upload's simple
        # command: the classified occurrence must still see it, so the
        # no-redirection rule rejects this spelling.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"].replace("gh release upload", "2>/dev/null gh release upload")
    malicious_case(
        "publish-leading-redirect-upload",
        when("release.yml", publish_leading_redirect_upload),
        "the publish upload invocation uses no shell redirections",
    )

    def publish_second_redirect_upload(data):
        # A trailing redirection does not end the command: this second upload
        # is still counted and breaks exactly-once.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": "gh release upload \"$TAG\" notes.txt --repo \"$GITHUB_REPOSITORY\" --clobber > /dev/null\n",
            }
        )
    malicious_case(
        "publish-second-redirect-upload",
        when("release.yml", publish_second_redirect_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_interposed_redirect_upload(data):
        # A redirection between the executable and its arguments does not
        # hide the command: the argv is recognized across it and this second
        # upload breaks exactly-once. The old adjacent-word matcher saw no
        # three adjacent command words here at all.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": "gh release >/dev/null upload \"$TAG\" notes.txt --repo \"$GITHUB_REPOSITORY\" --clobber\n",
            }
        )
    malicious_case(
        "publish-interposed-redirect-upload",
        when("release.yml", publish_interposed_redirect_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_lex_error_after_upload(data):
        # Bash executes the complete upload before reporting the unmatched
        # quote: the completed line must still count, and the unparseable
        # remainder must fail closed as an unclassifiable occurrence.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": (
                    "gh 'release' upload \"$TAG\" notes.txt --repo \"$GITHUB_REPOSITORY\" --clobber\n"
                    "echo 'unterminated\n"
                ),
            }
        )
    malicious_case(
        "publish-lex-error-after-upload",
        when("release.yml", publish_lex_error_after_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_continuation_split_upload(data):
        # The second upload's raw text never contains the single-space command
        # phrase, so only whitespace-normalized recognition across every run
        # block can count it.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": "gh release \\\n  upload \"$TAG\" notes.txt --repo \"$GITHUB_REPOSITORY\" --clobber\n",
            }
        )
    malicious_case(
        "publish-continuation-split-upload",
        when("release.yml", publish_continuation_split_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_word_continuation_upload(data):
        # The continuation sits inside the command word itself: bash removes
        # the backslash-newline pair without inserting anything, so this is a
        # single `upload` word — and a second upload — that only exact pair
        # removal can count.
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Upload notes",
                "run": "gh relea\\\nse upload \"$TAG\" notes.txt --repo \"$GITHUB_REPOSITORY\" --clobber\n",
            }
        )
    malicious_case(
        "publish-word-continuation-upload",
        when("release.yml", publish_word_continuation_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def publish_comment_backslash_upload(data):
        # A comment ends at the physical newline, so a comment line's trailing
        # backslash cannot absorb the next executable line: bash runs it, and
        # the checker must still count this second upload.
        for step in data["jobs"]["publish"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release upload" in step["run"]:
                step["run"] = step["run"] + (
                    "# defer the notes upload \\\n"
                    "gh release upload \"$TAG\" notes.txt --repo \"$GITHUB_REPOSITORY\" --clobber\n"
                )
    malicious_case(
        "publish-comment-backslash-upload",
        when("release.yml", publish_comment_backslash_upload),
        "only the publish job uploads release assets, as a single parseable invocation",
    )

    def weekly_second_enumeration(data):
        for step in data["jobs"]["release"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release list" in step["run"]:
                step["run"] = step["run"] + "gh release list --repo \"$GITHUB_REPOSITORY\" --limit 1 >/dev/null\n"
    malicious_case(
        "weekly-same-step-second-enumeration",
        when("weekly-patch-release.yml", weekly_second_enumeration),
        "weekly release enumerates GitHub releases exactly once",
    )

    def weekly_spaced_second_enumeration(data):
        # Tab and multi-space spacing keeps the raw single-space command phrase
        # out of the second step entirely; normalized recognition must still
        # count the enumeration.
        data["jobs"]["release"]["steps"].append(
            {
                "name": "Second enumeration",
                "run": "\tgh  release\tlist --repo \"$GITHUB_REPOSITORY\" --limit 1 >/dev/null\n",
            }
        )
    malicious_case(
        "weekly-spaced-second-enumeration",
        when("weekly-patch-release.yml", weekly_spaced_second_enumeration),
        "weekly release enumerates GitHub releases exactly once",
    )

    def weekly_quoted_word_second_enumeration(data):
        # Counting and classification share one token stream: the quoted word
        # spelling is still an occurrence at its position, so a mid-line
        # second enumeration cannot dodge the exactly-once comparison the
        # way the raw phrase substring counting allowed.
        for step in data["jobs"]["release"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release list" in step["run"]:
                step["run"] = step["run"] + (
                    "echo checking && gh 'release' list --repo \"$GITHUB_REPOSITORY\" --limit 1 >/dev/null\n"
                )
    malicious_case(
        "weekly-quoted-word-second-enumeration",
        when("weekly-patch-release.yml", weekly_quoted_word_second_enumeration),
        "weekly release enumerates GitHub releases exactly once",
    )

    def weekly_unrecognized_enumeration(data):
        for step in data["jobs"]["release"]["steps"]:
            if isinstance(step, dict) and isinstance(step.get("run"), str) and "gh release list" in step["run"]:
                step["run"] = step["run"] + "tags2=$(gh release list --limit 1)\n"
    malicious_case(
        "weekly-unrecognized-enumeration",
        when("weekly-patch-release.yml", weekly_unrecognized_enumeration),
        "weekly release enumerates GitHub releases exactly once",
    )

    def weekly_nested_string_enumeration(data):
        # A second enumeration hidden in a double-quoted bash -c string
        # dequotes to one word token, so only phrase containment sees it:
        # the weekly exactly-once comparison must fail closed on it.
        data["jobs"]["release"]["steps"].append(
            {
                "name": "Second enumeration",
                "run": 'bash -c "gh release list --repo \\"$GITHUB_REPOSITORY\\" --limit 1"\n',
            }
        )
    malicious_case(
        "weekly-nested-string-enumeration",
        when("weekly-patch-release.yml", weekly_nested_string_enumeration),
        "weekly release enumerates GitHub releases exactly once",
    )

    def weekly_flag_via_inline_comment(data):
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(
                        " --exclude-drafts --exclude-pre-releases",
                        " # --exclude-drafts --exclude-pre-releases",
                    )
    malicious_case(
        "weekly-flag-via-inline-comment",
        when("weekly-patch-release.yml", weekly_flag_via_inline_comment),
        "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
    )

    def weekly_flag_via_pipeline_command(data):
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(
                        " --exclude-drafts --exclude-pre-releases ",
                        " | grep --exclude-drafts --exclude-pre-releases ",
                    )
    malicious_case(
        "weekly-flag-via-pipeline-command",
        when("weekly-patch-release.yml", weekly_flag_via_pipeline_command),
        "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
    )

    def weekly_flag_via_redirect_target(data):
        # A redirection target is a filename for the shell, not an option to
        # gh: bash passes only --exclude-drafts here, so the sole enumeration
        # must not count the target as the missing --exclude-pre-releases.
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(
                        " --exclude-drafts --exclude-pre-releases",
                        " --exclude-drafts > --exclude-pre-releases",
                    )
    malicious_case(
        "weekly-flag-via-redirect-target",
        when("weekly-patch-release.yml", weekly_flag_via_redirect_target),
        "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
    )

    def weekly_attached_pipe_enumeration(data):
        # An unquoted pipe attached to the preceding word must still end the
        # command span, so the later command's flags are not attributed to gh.
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(
                        "--limit 1000 --exclude-drafts",
                        "--limit 1000|cat --exclude-drafts",
                    )
    malicious_case(
        "weekly-attached-pipe-enumeration",
        when("weekly-patch-release.yml", weekly_attached_pipe_enumeration),
        "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
    )

    def weekly_forbidden_trigger(data):
        block = data.get(True, data.get("on"))
        block["push"] = {"branches": ["main"]}
    malicious_case(
        "weekly-forbidden-push-trigger",
        when("weekly-patch-release.yml", weekly_forbidden_trigger),
        "weekly-patch-release.yml has exactly the allowed event triggers",
    )

    def weekly_job_permission_override(data):
        data["jobs"]["release"]["permissions"] = {"contents": "write", "actions": "write", "issues": "write"}
    malicious_case(
        "weekly-job-permission-override",
        when("weekly-patch-release.yml", weekly_job_permission_override),
        "every weekly release job has effectively only contents and actions write access",
    )

    def weekly_unanchored_filter(data):
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(WEEKLY_TAG_FILTER, r"^v[0-9]+")
    malicious_case(
        "weekly-unanchored-tag-filter",
        when("weekly-patch-release.yml", weekly_unanchored_filter),
        "weekly release selects stable vX.Y.Z tags with the complete anchored filter",
    )

    def weekly_draft_exclusion_disabled(data):
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(" --exclude-drafts", " --exclude-drafts=false")
    malicious_case(
        "weekly-draft-exclusion-disabled",
        when("weekly-patch-release.yml", weekly_draft_exclusion_disabled),
        "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
    )

    def weekly_pre_release_exclusion_disabled(data):
        for job in data["jobs"].values():
            for step in job.get("steps") or []:
                if isinstance(step, dict) and isinstance(step.get("run"), str):
                    step["run"] = step["run"].replace(" --exclude-pre-releases", " --exclude-pre-releases=false")
    malicious_case(
        "weekly-pre-release-exclusion-disabled",
        when("weekly-patch-release.yml", weekly_pre_release_exclusion_disabled),
        "weekly release excludes drafts and pre-releases with effective (non-disabled) flags",
    )

    malicious_case(
        "dependabot-actor-gate-removed",
        when("dependabot-auto-merge.yml", lambda data: data["jobs"]["auto-merge"].update({"if": None})),
        "the privileged merge job is gated on the dependabot[bot] actor with the intended comparison direction",
    )
    malicious_case(
        "dependabot-inverted-gate",
        when("dependabot-auto-merge.yml", lambda data: data["jobs"]["auto-merge"].update({"if": "github.actor != 'dependabot[bot]'"})),
        "the privileged merge job is gated on the dependabot[bot] actor with the intended comparison direction",
    )

    def dependabot_misplaced_gate(data):
        job = data["jobs"]["auto-merge"]
        job["if"] = None
        for step in job["steps"]:
            if step.get("id") == "metadata":
                step["if"] = "github.actor == 'dependabot[bot]'"
    malicious_case(
        "dependabot-misplaced-gate",
        when("dependabot-auto-merge.yml", dependabot_misplaced_gate),
        "the privileged merge job is gated on the dependabot[bot] actor with the intended comparison direction",
    )

    malicious_case(
        "discovery-broadened-default-permissions",
        when("property-discovery.yml", lambda data: data.update(permissions={"contents": "read", "issues": "write"})),
        "property discovery defaults to read-only contents permission",
    )

    def discovery_broadened_upload(data):
        for step in data["jobs"]["filesystem-linux"]["steps"]:
            if isinstance(step, dict) and str(step.get("uses", "")).startswith("actions/upload-artifact@"):
                step["with"]["path"] = "${{ runner.temp }}/"
    malicious_case(
        "discovery-broadened-upload-path",
        when("property-discovery.yml", discovery_broadened_upload),
        "every discovery upload artifact path is exactly the scoped runner-temp property directory with bounded retention",
    )

    def reporter_extra_run_step(data):
        data["jobs"]["report"]["steps"].append({"name": "Extra shell step", "run": "echo hello"})
    malicious_case(
        "reporter-extra-run-step",
        when("property-discovery.yml", reporter_extra_run_step),
        "the reporter is a single fixed github-script step without checkout or shell execution",
    )

    def release_mixed_case_duplicate_upload(data):
        data["jobs"]["publish"]["steps"].append(
            {
                "name": "Extra artifact upload",
                "uses": "Actions/Upload-Artifact@v7",
                "with": {"name": "extra", "path": "."},
            }
        )
    malicious_case(
        "release-mixed-case-duplicate-upload",
        when("release.yml", release_mixed_case_duplicate_upload),
        "the release workflow uploads exactly one artifact: the build step at the exact per-matrix path",
    )

    print(f"PASS: self-test ({len(cases_run)} malicious mutations rejected with their intended check messages, harmless mutations accepted)")

for line in main_entries:
    print(line)
if main_failures:
    raise SystemExit(f"workflow policy checks failed: {len(main_failures)}")
print(f"workflow policy checks passed ({workflow_count} workflow file(s))")
PY
