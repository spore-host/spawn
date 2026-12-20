#!/usr/bin/env python3
"""Merge deploy parameters: explicit override > live stack value > template default.

spawn#650. `make deploy` previously asserted all 13 of its own defaults on every
run, so the documented command would have:

  - set DryRun true on a stack running DryRun=false, DISARMING the live production
    reaper — it keeps running and reporting, it just stops terminating anything,
    which is invisible until something outlives its TTL;
  - turned DnsSweep off and blanked DnsZoneId/DnsDomain;
  - detached AlarmTopicArn, so every failure alarm in the stack fires into nothing
    — including the not-invoked alarm that exists to catch a stopped reaper.

The Makefile's own comments explain the OPPOSITE hazard very carefully: an omitted
parameter becomes UsePreviousValue and is therefore unreachable, which is why #438
could not be enabled from `make deploy`. Passing everything explicitly fixed that
and created this. Read-then-write fixes both: an unspecified parameter keeps what
is deployed, and anything passed explicitly still gets through.

Pure: all three inputs arrive as JSON on argv, nothing calls AWS here, so the
merge is unit-testable without a stack.
"""

from __future__ import annotations

import json
import sys


def merge(summary: dict, live: list, explicit: dict) -> tuple[dict, list]:
    """Return (merged params, change notes).

    summary  — `aws cloudformation get-template-summary` output. Authoritative for
               WHICH parameters exist and their defaults; using it rather than
               parsing the YAML avoids hand-rolling a CFN parser (!Sub, !Ref and
               friends make that a bad idea).
    live     — `aws cloudformation describe-stacks --query Stacks[0].Parameters`,
               or [] for a stack that does not exist yet.
    explicit — only the values the caller actually set, as decided by Make's
               $(origin ...). A Makefile default is NOT explicit, which is the
               whole point.
    """
    declared = [p["ParameterKey"] for p in summary.get("Parameters", [])]
    defaults = {
        p["ParameterKey"]: p.get("DefaultValue")
        for p in summary.get("Parameters", [])
    }
    current = {p["ParameterKey"]: p["ParameterValue"] for p in live}

    merged: dict[str, str] = {}
    notes: list[str] = []

    for key in declared:
        if key in REAP_CONFIRMATIONS.values():
            continue  # derived below, never inherited
        if key in explicit:
            value = explicit[key]
            was = current.get(key)
            if was is not None and was != value:
                notes.append(f"  {key}: {was!r} -> {value!r}  (explicit)")
            elif was is None:
                notes.append(f"  {key}: (new) -> {value!r}  (explicit)")
            merged[key] = value
        elif key in current:
            # Keep what is deployed. This is the line that makes the dangerous
            # direction impossible rather than merely discouraged.
            merged[key] = current[key]
        elif defaults.get(key) is not None:
            # No live value AND no override: this is a template default being
            # ASSERTED, not inherited. On a fresh stack that is correct; against an
            # existing stack whose read failed it is how the production reaper got
            # disarmed, so it must be reported as a change rather than counted as
            # "nothing happened" (#650 follow-up). Against a stack that was read,
            # it is a parameter this template adds (CalqueIdle, spawn#1657): a
            # change too, and said so, with the value it starts at.
            merged[key] = defaults[key]
            if not current:
                notes.append(f"  {key}: (template default) -> {defaults[key]!r}")
            else:
                notes.append(f"  {key}: (new parameter) -> {defaults[key]!r}  (template default)")
        # else: no explicit value, not deployed, no default -> let CFN complain,
        # rather than inventing one here.

    # A reap's confirmation (spawn#1657) is derived from its switch, never
    # inherited and never set: the deployed Version when this deploy sets the
    # switch to reap, cleared otherwise. The reaper runs an unconfirmed reap as
    # report, so a stack that carries a reap from before spawn#1657, or a
    # code-only deploy onto one, deletes nothing until a deploy asks for it.
    for switch, conf in REAP_CONFIRMATIONS.items():
        if conf not in declared:
            continue
        want = ""
        if merged.get(switch) == "reap" and explicit.get(switch) == "reap":
            want = merged.get("Version") or "true"
        if conf in explicit and explicit[conf] != want:
            notes.append(f"  {conf}: the explicit {explicit[conf]!r} is ignored: it is derived from {switch}")
        was = current.get(conf)
        if was is None:
            notes.append(f"  {conf}: (new) -> {want!r}  (derived from {switch})")
        elif was != want:
            notes.append(f"  {conf}: {was!r} -> {want!r}  (derived from {switch})")
        merged[conf] = want

    # An explicit key the template does not declare is a typo, and silently
    # dropping it would mean a deploy that looks like it did what you asked.
    for key in explicit:
        if key not in declared:
            raise SystemExit(
                f"merge_deploy_params: {key} is not a parameter of this template.\n"
                f"Declared: {', '.join(sorted(declared))}"
            )

    return merged, notes


# The switches whose `reap` deletes (spawn#1657): AccountIdle spawn's footprint,
# CalqueIdle calque's, in an account idle past the grace. Before spawn#1657 the
# reaper's AccountIdle=reap only reported, so a stack carrying it would start
# deleting on a deploy that never mentioned it.
REAP_SWITCHES = {"AccountIdle": "ACCOUNT_IDLE", "CalqueIdle": "CALQUE_IDLE"}

# Each reap switch's confirmation parameter (reaperconfig's
# REAPER_*_REAP_CONFIRMED): merge derives it, and the reaper runs the switch's
# reap as report without it.
REAP_CONFIRMATIONS = {"AccountIdle": "AccountIdleReapConfirmed", "CalqueIdle": "CalqueIdleReapConfirmed"}


def carried_reaps(merged: dict, explicit: dict) -> list:
    """The REAP_SWITCHES the merge sends as reap without this deploy naming them.

    A deploy that carries a live reap it was not asked about is refused: the
    caller must say ACCOUNT_IDLE=reap (or CALQUE_IDLE=reap) to deploy a reaper
    that deletes, every time, or set it to report.
    """
    return [k for k in REAP_SWITCHES if merged.get(k) == "reap" and explicit.get(k) != "reap"]


def as_yaml(params: dict) -> str:
    """CFN parameter-overrides file. Quoted values, because an empty string is the
    case that broke the inline Key=Value form (see the Makefile's comment)."""
    return "".join(f'{k}: "{v}"\n' for k, v in params.items())


def main(argv: list[str]) -> int:
    if len(argv) != 4:
        print(
            "usage: merge_deploy_params.py <summary.json> <live.json> <explicit.txt>",
            file=sys.stderr,
        )
        return 2

    with open(argv[1]) as fh:
        summary = json.load(fh)
    with open(argv[2]) as fh:
        live = json.load(fh) or []
    # `CfnKey=value` lines, one per explicitly-supplied parameter. Split on the
    # FIRST '=' only: values are ARNs, region lists and cron expressions, and an
    # empty value (NotifyUrl=) must survive as "".
    explicit = {}
    with open(argv[3]) as fh:
        for line in fh:
            line = line.rstrip("\n")
            if not line:
                continue
            key, _, value = line.partition("=")
            explicit[key] = value

    merged, notes = merge(summary, live, explicit)

    carried = carried_reaps(merged, explicit)
    if carried:
        bar = "!" * 78
        print(bar, file=sys.stderr)
        for key in carried:
            print(
                f"REFUSED: {key}=reap is live on this stack, and this deploy did not ask for it.\n"
                f"  This reaper's {key}=reap DELETES (spawn#1657): every row of the account-idle\n"
                f"  teardown its guard allows, in an account idle past the grace. A reaper built\n"
                f"  before spawn#1657 only reported under it, so carrying it over would arm the\n"
                f"  deletion on a deploy that never mentioned it.\n"
                f"  To deploy it deleting:  make deploy {REAP_SWITCHES[key]}=reap ...\n"
                f"  To keep it reporting:   make deploy {REAP_SWITCHES[key]}=report ...",
                file=sys.stderr,
            )
        print(bar, file=sys.stderr)
        return 1
    for key in REAP_SWITCHES:
        if merged.get(key) == "reap":
            print(
                f"!!! {key}=reap (explicit): this reaper DELETES the account-idle teardown's "
                "deletable rows in an account idle past the grace (spawn#1657).",
                file=sys.stderr,
            )

    if not live:
        # The loudest case, because it is the dangerous one: every parameter comes
        # from the template, and for DryRun that default is 'true' — i.e. a reaper
        # that silently stops terminating anything.
        print(
            "WARNING: no live stack parameters were read, so ALL %d parameters below "
            "come from TEMPLATE DEFAULTS. If the stack exists, this will RESET it." % len(merged),
            file=sys.stderr,
        )

    if notes:
        print("deploy will CHANGE:", file=sys.stderr)
        for n in notes:
            print(n, file=sys.stderr)
    else:
        inherited = sum(1 for k in merged if k in {p["ParameterKey"] for p in live} and k not in explicit)
        print(
            "deploy changes no parameters (code only); "
            f"{inherited} inherited from the live stack.",
            file=sys.stderr,
        )

    sys.stdout.write(as_yaml(merged))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
