#!/usr/bin/env python3
"""Select complete, disjoint CI slices from Go's actual package/test inventories."""
import argparse
import re
from pathlib import Path

PREFIX = "github.com/benhook1013/FireController/"
FAMILIES = {"backup": 8, "reviewexec": 12, "reviews": 4, "reviewruntime": 2}
REST_SHARDS = 2
REVIEWEXEC_TAIL = "reviewexec-1b"
# Each of these runs several complete backup validations under the race
# detector. Keep them out of the saturated backup-5 slice without adding
# a job or changing the package timeout or shared CI slots.
BACKUP_TEST_SHARD = {
    "TestManagedSnapshotsSerialRetentionAndReadOnlyStatus": 0,
    "TestRoundAdoptionInventoryRoundTrip": 3,
    "TestSelectionInventoryRealRunRoundTrip": 3,
}


def shards():
    counts = {**FAMILIES, "rest": REST_SHARDS}
    return [REVIEWEXEC_TAIL if family == "reviewexec" and index == 7 else f"{family}-{index}"
            for index in range(max(counts.values()))
            for family, count in counts.items() if index < count]


def select_packages(shard, inventory):
    if shard not in shards():
        raise ValueError("unknown Go test shard")
    packages = inventory.splitlines()
    if not packages or len(packages) != len(set(packages)) or any(
        not p.startswith(PREFIX) or not re.fullmatch(r"[\w./-]+", p) for p in packages
    ):
        raise ValueError("invalid or duplicate Go package inventory")
    family, index = shard.rsplit("-", 1)
    if family != "rest":
        package = PREFIX + "internal/" + family
        if package not in packages:
            raise ValueError("partitioned package absent from Go inventory")
        return [package]
    isolated = {PREFIX + "internal/" + name for name in FAMILIES}
    remaining = sorted(set(packages) - isolated, key=lambda name: name.encode("utf-8"))
    selected = remaining[int(index)::REST_SHARDS]
    if not selected:
        raise ValueError("empty remaining-package shard")
    return selected


def select_tests(shard, package, inventory):
    if shard not in shards():
        raise ValueError("unknown Go test shard")
    family, index = ("reviewexec", "7") if shard == REVIEWEXEC_TAIL else shard.rsplit("-", 1)
    if family not in FAMILIES or package != PREFIX + "internal/" + family:
        raise ValueError("test partition/package mismatch")
    names = []
    for line in inventory.splitlines():
        if re.fullmatch(r"(?:Test|Example|Fuzz)\w*", line):
            names.append(line)
        elif re.fullmatch(r"Benchmark\w*", line) or re.fullmatch(r"ok\s+" + re.escape(package) + r"\s+.*", line):
            continue
        else:
            raise ValueError("unexpected Go test discovery output")
    # Internal and external test packages can register the same top-level name.
    # Go's -run expression selects every implementation, so keep that name in
    # one deterministic partition rather than rejecting valid discovery output.
    names = sorted(set(names), key=lambda name: name.encode("utf-8"))
    count = FAMILIES[family]
    partitions = [[] for _ in range(count)]
    for position, name in enumerate(names):
        index_for_name = position % count
        if family == "backup":
            index_for_name = BACKUP_TEST_SHARD.get(name, index_for_name)
        partitions[index_for_name].append(name)
    sets = [set(part) for part in partitions]
    if any(not part for part in sets) or set().union(*sets) != set(names) or sum(map(len, sets)) != len(names):
        raise ValueError("incomplete or empty Go test partition")
    return "^(" + "|".join(re.escape(name) for name in partitions[int(index)]) + ")$"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("shard", choices=shards())
    parser.add_argument("packages", type=Path)
    parser.add_argument("--tests", type=Path)
    args = parser.parse_args()
    try:
        selected = select_packages(args.shard, args.packages.read_text(encoding="utf-8"))
        family = args.shard.rsplit("-", 1)[0]
        result = {"packages": " ".join(selected), "partitioned": str(family != "rest").lower()}
        if args.tests:
            if len(selected) != 1:
                raise ValueError("test inventory requires one partitioned package")
            result["run"] = select_tests(args.shard, selected[0], args.tests.read_text(encoding="utf-8"))
        for key, value in result.items():
            print(f"{key}={value}")
    except (ValueError, OSError) as error:
        parser.exit(1, f"CI selection failed: {error}\n")


if __name__ == "__main__":
    main()
