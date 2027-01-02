#!/usr/bin/env python3
"""Mutation check of deploy/pi/accept_agent_join_test.sh.

Each mutant in mutants.json breaks one judgement of deploy/pi/accept-agent-join.sh, as exact
(old, new) text replacements that each occur once in the driver. The test must fail on it.

Run from the repository root:

  python3 deploy/pi/mutants/run_mutants.py          # this shard's share (HEAVY_SHARD of HEAVY_SHARDS)
  python3 deploy/pi/mutants/run_mutants.py --list   # the units and the shard of each

A shard first runs the whole test with the unmutated driver: the control, which must pass. Then it
runs the whole test once for each of its mutants. Then its witness cases (witnesses.json): a case
that is not in the test, with the change to the test's fake it needs, in a cut test (the test's
setup, the case and the end), run once with the unmutated driver (which must pass) and once for
each mutant the case names. One line per run:

  RESULT <label> exit=<n> seconds=<s> <verdict> | <first line that names a failed case>

Verdicts: control-pass, control-FAIL; caught (the test failed), survived (the test passed),
UNKNOWN (no verdict line, or the time limit). Exit status: 0 when every control of the shard
passed, 1 when one failed.
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
PI = os.path.dirname(HERE)
DRIVER = "accept-agent-join.sh"
TEST = "accept_agent_join_test.sh"
COPIED = [DRIVER, TEST, "test-pi.env", "pi-lib.sh"]
RUN_S = int(os.environ.get("MUTANT_RUN_S", "1500"))


def read(name):
    with open(os.path.join(PI, name)) as f:
        return f.read()


def mutate(driver, pairs, name):
    for old, new in pairs:
        n = driver.count(old)
        if n != 1:
            raise SystemExit("mutant %s: %r occurs %d times in the driver" % (name, old[:80], n))
        driver = driver.replace(old, new)
    return driver


def cut_test(test, fake, case, tell):
    """The test's setup (up to '# ---- usage ----'), the fake changes, the tell_agent helpers when
    the case needs them, the case, and the test's end (from name='done')."""
    lines = test.split("\n")
    usage = lines.index("# ---- usage ----")
    done = lines.index("name='done'")
    prelude = "\n".join(lines[:usage])
    for old, new in fake:
        if prelude.count(old) != 1:
            raise SystemExit("witness: %r occurs %d times in the test's setup" % (old[:80], prelude.count(old)))
        prelude = prelude.replace(old, new)
    out = [prelude]
    if tell:
        start = next(i for i, l in enumerate(lines) if l.startswith("# run_tell ARGS"))
        put_back = lines.index("unit_put_back() {", start)
        end = lines.index("}", put_back)
        out.append("\n".join(lines[start:end + 1]))
    out.append(case.strip("\n"))
    out.append("\n".join(lines[done:]))
    return "\n\n".join(out) + "\n"


def run(label, driver, test, control):
    d = tempfile.mkdtemp(prefix="mutant-")
    try:
        for name in COPIED:
            shutil.copy(os.path.join(PI, name), os.path.join(d, name))
        with open(os.path.join(d, DRIVER), "w") as f:
            f.write(driver)
        with open(os.path.join(d, TEST), "w") as f:
            f.write(test)
        os.makedirs(os.path.join(d, "tmp"))
        env = dict(os.environ, TMPDIR=os.path.join(d, "tmp"), GHOST_WISPR_TEST_TMP_ON_DISK="1")
        started = time.time()
        p = subprocess.run(["timeout", "-k", "30", str(RUN_S), "bash", os.path.join(d, TEST)],
                           stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                           env=env, text=True, errors="replace")
        seconds = round(time.time() - started)
    finally:
        shutil.rmtree(d, ignore_errors=True)
    lines = p.stdout.splitlines()
    failed = next((l for l in lines if l.startswith("accept agent join test FAILED")), "")
    passed = any(l.startswith("accept agent join test passed") for l in lines)
    if control:
        verdict = "control-pass" if p.returncode == 0 and passed else "control-FAIL"
    elif p.returncode == 0 and passed:
        verdict = "survived"
    elif p.returncode not in (0, 124, 137) and failed:
        verdict = "caught"
    else:
        verdict = "UNKNOWN"
    print("RESULT %s exit=%d seconds=%d %s | %s" % (label, p.returncode, seconds, verdict, failed), flush=True)
    if verdict in ("control-FAIL", "UNKNOWN"):
        print("--- last lines of %s ---" % label)
        print("\n".join(lines[-40:]), flush=True)
    return verdict


def units():
    with open(os.path.join(HERE, "mutants.json")) as f:
        mutants = json.load(f)
    with open(os.path.join(HERE, "witnesses.json")) as f:
        witnesses = json.load(f)
    out = [("mutant", name, mutants[name]) for name in sorted(mutants)]
    out += [("witness", name, witnesses[name]) for name in sorted(witnesses)]
    return mutants, out


def main():
    shard = int(os.environ.get("HEAVY_SHARD", "0"))
    shards = int(os.environ.get("HEAVY_SHARDS", "1"))
    mutants, all_units = units()
    mine = [u for i, u in enumerate(all_units) if i % shards == shard]
    if sys.argv[1:] == ["--list"]:
        for i, (kind, name, _) in enumerate(all_units):
            print("%d %s %s" % (i % shards, kind, name))
        return 0
    driver, test = read(DRIVER), read(TEST)
    # Every mutant must apply before anything runs.
    for name, pairs in mutants.items():
        mutate(driver, pairs, name)
    print("shard %d of %d: %d units" % (shard, shards, len(mine)), flush=True)
    controls_ok = run("none@whole", driver, test, True) == "control-pass"
    for kind, name, data in mine:
        if kind == "mutant":
            run("%s@whole" % name, mutate(driver, data, name), test, False)
            continue
        cut = cut_test(test, data["fake"], data["case"], data["tell"])
        controls_ok = run("none@w_%s" % name, driver, cut, True) == "control-pass" and controls_ok
        for m in data["mutants"]:
            run("%s@w_%s" % (m, name), mutate(driver, mutants[m], m), cut, False)
    return 0 if controls_ok else 1


if __name__ == "__main__":
    sys.exit(main())
