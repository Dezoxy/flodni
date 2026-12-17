"""Check independent statement and branch coverage for the bridge module."""

import argparse
import json
from pathlib import Path

TARGET = "bridge/flodni_bridge.py"


def meets_threshold(summary, covered_key, total_key, label, minimum):
    covered, total = summary[covered_key], summary[total_key]
    if (
        type(covered) is not int
        or type(total) is not int
        or not 0 <= covered <= total
        or total == 0
    ):
        raise ValueError(f"invalid {label} coverage counts")
    passed = covered * 100 >= minimum * total
    result = "PASS" if passed else "FAIL"
    print(
        f"{result} {label}: {covered}/{total} ({covered / total:.2%}), minimum {minimum}%"
    )
    return passed


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("report", type=Path, help="Coverage.py JSON report")
    args = parser.parse_args()
    try:
        report = json.loads(args.report.read_text(encoding="utf-8"))
        if report["meta"]["branch_coverage"] is not True:
            raise ValueError("report is missing branch measurement")
        summary = report["files"][TARGET]["summary"]
        statements = meets_threshold(
            summary, "covered_lines", "num_statements", "Statements", 90
        )
        branches = meets_threshold(
            summary, "covered_branches", "num_branches", "Branches", 85
        )
    except (OSError, KeyError, TypeError, ValueError) as error:
        parser.exit(1, f"Unable to check coverage for {TARGET}: {error}\n")
    return 0 if statements and branches else 1


if __name__ == "__main__":
    raise SystemExit(main())
