#!/usr/bin/env python3
"""Visualize the Wayfinder Phase 5 benchmark results.

This script reads only the artifacts produced by the benchmark runner:

    results/benchmark.json
    results/benchmark.csv

It contains no benchmark constants. Every value plotted comes from those
files, and a chart whose data is empty says so instead of drawing invented
values.

Usage:
    python scripts/plot-benchmark-results.py \
        --json results/benchmark.json \
        --csv results/benchmark.csv \
        --outdir results/plots
"""

from __future__ import annotations

import argparse
import csv
import json
import sys
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

try:
    import matplotlib

    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
except ImportError as exc:  # pragma: no cover - environment dependent
    print(f"matplotlib is required to generate charts: {exc}", file=sys.stderr)
    raise SystemExit(2)

from matplotlib.ticker import MaxNLocator

PEER_COLORS = (
    "#1f77b4",
    "#d62728",
    "#2ca02c",
    "#9467bd",
    "#ff7f0e",
    "#8c564b",
    "#e377c2",
    "#7f7f7f",
)

REQUIRED_CSV_COLUMNS = (
    "timestamp",
    "scenario",
    "condition_kind",
    "strategy",
    "request_id",
    "duration_ms",
    "bytes_transferred",
    "success",
)


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Plot measured Wayfinder benchmark results."
    )
    parser.add_argument("--json", default="results/benchmark.json")
    parser.add_argument("--csv", default="results/benchmark.csv")
    parser.add_argument("--outdir", default="results/plots")
    return parser.parse_args()


def load_json(path: Path) -> dict:
    with path.open("r", encoding="utf-8") as handle:
        return json.load(handle)


def load_csv(path: Path) -> list[dict]:
    with path.open("r", encoding="utf-8", newline="") as handle:
        reader = csv.DictReader(handle)
        missing = [c for c in REQUIRED_CSV_COLUMNS if c not in (reader.fieldnames or [])]
        if missing:
            raise SystemExit(f"{path} is missing required columns: {', '.join(missing)}")
        return list(reader)


def peer_colors(peers: list[str]) -> dict[str, str]:
    return {peer: PEER_COLORS[i % len(PEER_COLORS)] for i, peer in enumerate(peers)}


def save(fig, outdir: Path, name: str) -> Path:
    target = outdir / name
    fig.savefig(target, dpi=140, bbox_inches="tight")
    plt.close(fig)
    print(f"wrote {target}")
    return target


def no_data(outdir: Path, name: str, reason: str) -> Path:
    fig, ax = plt.subplots(figsize=(8, 3.5))
    ax.text(0.5, 0.5, f"No measured data\n{reason}", ha="center", va="center", fontsize=12)
    ax.set_axis_off()
    fig.tight_layout()
    return save(fig, outdir, name)


def strategies_of(report: dict) -> list[str]:
    out: list[str] = []
    for scenario in report.get("scenarios") or []:
        for entry in scenario.get("strategies") or []:
            name = entry.get("strategy")
            if name and name not in out:
                out.append(name)
    return out


def executed_scenarios(report: dict):
    return [s for s in (report.get("scenarios") or []) if s.get("executed")]


def strategy_map(scenario: dict) -> dict[str, dict]:
    return {e["strategy"]: e for e in (scenario.get("strategies") or [])}


def grouped_bar(
    outdir: Path,
    name: str,
    report: dict,
    field: str,
    ylabel: str,
    title: str,
    value_format: str = "{:.2f}",
) -> Path:
    scenarios = executed_scenarios(report)
    strategies = strategies_of(report)
    if not scenarios or not strategies:
        return no_data(outdir, name, "no executed scenarios in the report")

    labels = [s["name"] for s in scenarios]
    width = 0.8 / max(len(strategies), 1)
    fig, ax = plt.subplots(figsize=(max(10, 1.5 * len(labels)), 5))
    for index, strategy in enumerate(strategies):
        values = []
        for scenario in scenarios:
            entry = strategy_map(scenario).get(strategy)
            value = entry.get(field) if entry else None
            values.append(float(value) if isinstance(value, (int, float)) else 0.0)
        offsets = [i + (index - (len(strategies) - 1) / 2) * width for i in range(len(labels))]
        bars = ax.bar(offsets, values, width=width, label=strategy)
        for bar, value in zip(bars, values):
            if value > 0:
                ax.annotate(
                    value_format.format(value),
                    (bar.get_x() + bar.get_width() / 2, bar.get_height()),
                    textcoords="offset points",
                    xytext=(0, 3),
                    ha="center",
                    fontsize="x-small",
                    rotation=90,
                )
    ax.set_xticks(range(len(labels)))
    ax.set_xticklabels(labels, rotation=20, ha="right")
    ax.set_ylabel(ylabel)
    use_log = _needs_log(scenarios, field)
    ax.set_title(title + (" (log scale)" if use_log else ""))
    if use_log:
        ax.set_yscale("log")
    ax.legend(loc="best", fontsize="small")
    ax.grid(axis="y", alpha=0.3)
    ax.yaxis.set_major_locator(MaxNLocator(nbins=8))
    fig.tight_layout()
    return save(fig, outdir, name)


def _needs_log(scenarios, field: str) -> bool:
    values = [
        float(e[field])
        for s in scenarios
        for e in (s.get("strategies") or [])
        if isinstance(e.get(field), (int, float)) and e[field] > 0
    ]
    if not values:
        return False
    # A rate limited scenario can be orders of magnitude slower than the rest.
    return max(values) / min(values) > 50


def plot_average_time(report: dict, outdir: Path) -> Path:
    return grouped_bar(
        outdir,
        "benchmark-average-transfer-time.png",
        report,
        "average_transfer_ms",
        "average measured transfer time (ms)",
        "Average transfer time by scenario (baseline vs Wayfinder)",
    )


def plot_p95_time(report: dict, outdir: Path) -> Path:
    return grouped_bar(
        outdir,
        "benchmark-p95-transfer-time.png",
        report,
        "p95_transfer_ms",
        "p95 measured transfer time (ms)",
        "P95 transfer time by scenario (baseline vs Wayfinder)",
    )


def plot_rates(report: dict, outdir: Path, field: str, name: str, title: str) -> Path:
    scenarios = executed_scenarios(report)
    strategies = strategies_of(report)
    if not scenarios or not strategies:
        return no_data(outdir, name, "no executed scenarios in the report")

    labels = [s["name"] for s in scenarios]
    width = 0.8 / max(len(strategies), 1)
    fig, ax = plt.subplots(figsize=(max(10, 1.5 * len(labels)), 5))
    any_value = False
    for index, strategy in enumerate(strategies):
        values = []
        for scenario in scenarios:
            entry = strategy_map(scenario).get(strategy)
            value = entry.get(field) if entry else None
            values.append(float(value) if isinstance(value, (int, float)) else 0.0)
        if any(values):
            any_value = True
        offsets = [i + (index - (len(strategies) - 1) / 2) * width for i in range(len(labels))]
        ax.bar(offsets, values, width=width, label=strategy)
    if not any_value:
        plt.close(fig)
        return no_data(
            outdir,
            name,
            f"no {field.replace('_', ' ')} was measured in this run",
        )
    ax.set_xticks(range(len(labels)))
    ax.set_xticklabels(labels, rotation=20, ha="right")
    ax.set_ylabel("fraction of requests")
    ax.set_title(title)
    ax.legend(loc="best", fontsize="small")
    ax.grid(axis="y", alpha=0.3)
    fig.tight_layout()
    return save(fig, outdir, name)


def plot_selection_distribution(report: dict, outdir: Path) -> Path:
    scenarios = executed_scenarios(report)
    if not scenarios:
        return no_data(outdir, "benchmark-peer-distribution.png", "no executed scenarios")

    peers = sorted(
        {
            peer
            for scenario in scenarios
            for entry in scenario.get("strategies") or []
            for peer in (entry.get("selected_peer_count") or {})
        }
    )
    if not peers:
        return no_data(outdir, "benchmark-peer-distribution.png", "no peer was selected")

    strategies = strategies_of(report)
    colors = peer_colors(peers)
    fig, axes = plt.subplots(
        len(scenarios), 1, figsize=(max(9, 1.4 * len(strategies)), 2.4 * len(scenarios)),
        squeeze=False,
    )
    for row, scenario in enumerate(scenarios):
        ax = axes[row][0]
        entries = scenario.get("strategies") or []
        names = [e["strategy"] for e in entries]
        bottom = [0.0] * len(names)
        for peer in peers:
            values = []
            for entry in entries:
                share = (entry.get("selection_share") or {}).get(peer, 0.0)
                values.append(float(share))
            ax.barh(names, values, left=bottom, label=peer, color=colors[peer])
            bottom = [b + v for b, v in zip(bottom, values)]
        ax.set_title(
            f"{scenario['name']} ({scenario.get('condition_kind')})", fontsize="small"
        )
        ax.set_xlim(0, 1)
        ax.tick_params(axis="y", labelsize="x-small")
    handles, labels = axes[0][0].get_legend_handles_labels()
    fig.legend(handles, labels, loc="upper right", ncol=len(peers), fontsize="small")
    fig.suptitle("Selected peer distribution (fraction of requests)", y=0.995)
    fig.tight_layout(rect=(0, 0, 1, 0.97))
    return save(fig, outdir, "benchmark-peer-distribution.png")


def plot_duration_by_scenario(report: dict, rows: list[dict], outdir: Path) -> Path:
    grouped: dict[tuple[str, str], list[float]] = defaultdict(list)
    for row in rows:
        try:
            duration = float(row["duration_ms"])
        except (TypeError, ValueError):
            continue
        if duration <= 0:
            continue
        grouped[(row["scenario"], row["strategy"])].append(duration)

    if not grouped:
        return no_data(outdir, "benchmark-transfer-durations.png", "no positive measured durations")

    scenarios = sorted({key[0] for key in grouped})
    strategies = sorted({key[1] for key in grouped})
    colors = peer_colors(strategies)
    fig, ax = plt.subplots(figsize=(max(10, 1.6 * len(scenarios)), 5))
    width = 0.8 / max(len(strategies), 1)
    for index, strategy in enumerate(strategies):
        data = [grouped.get((scenario, strategy), []) for scenario in scenarios]
        offsets = [i + (index - (len(strategies) - 1) / 2) * width for i in range(len(scenarios))]
        positions = offsets
        ax.boxplot(
            data,
            positions=positions,
            widths=width * 0.9,
            showmeans=True,
            patch_artist=True,
            boxprops={"facecolor": colors[strategy], "alpha": 0.6},
            medianprops={"color": "#333333"},
        )
        for offset, values in zip(offsets, data):
            if values:
                ax.annotate(
                    f"n={len(values)}",
                    (offset, max(values)),
                    textcoords="offset points",
                    xytext=(0, 4),
                    ha="center",
                    fontsize="x-small",
                    color="#444444",
                )
    ax.set_xticks(range(len(scenarios)))
    ax.set_xticklabels(scenarios, rotation=20, ha="right")
    ax.set_xlim(-0.6, len(scenarios) - 0.4)
    ax.set_ylabel("measured transfer duration (ms, log scale)")
    ax.set_title("Transfer duration distribution by scenario and strategy (per request)")
    ax.set_yscale("log")
    ax.grid(axis="y", alpha=0.3)
    fig.tight_layout()
    return save(fig, outdir, "benchmark-transfer-durations.png")


def write_summary(report: dict, rows: list[dict], outdir: Path) -> Path:
    environment = report.get("environment") or {}
    summary = report.get("summary") or {}
    lines = [
        "# Benchmark summary",
        "",
        f"- experiment_id: `{report.get('experiment_id', 'unknown')}`",
        f"- generated_at: `{report.get('generated_at', 'unknown')}`",
        f"- image: `{report.get('image_file', 'unknown')}`",
        f"- image size bytes: `{report.get('image_size_bytes', 'unknown')}`",
        f"- image sha256: `{report.get('image_sha256', 'unknown')}`",
        f"- scoring config: `{report.get('config_path', 'default')}`",
        f"- requests per strategy per scenario: `{rows[0].get('requests_per_strategy') if rows else 'unknown'}`",
        f"- concurrency: `{rows[0].get('concurrency') if rows else 'unknown'}`",
        f"- decision rows in CSV: `{len(rows)}`",
        "",
        "## Environment (results are only comparable within an identical block)",
        "",
    ]
    for key in ("os", "arch", "go_version", "num_cpu", "hostname", "network_mode", "loopback_only"):
        lines.append(f"- {key}: `{environment.get(key, 'unknown')}`")
    lines += [
        "",
        "## Aggregate summary as reported by the runner",
        "",
        "```json",
        json.dumps(summary, indent=2, sort_keys=True),
        "```",
        "",
        "## Scenarios and their measured means",
        "",
        "| scenario | condition | strategy | requests | avg ms | p95 ms | failure rate | fallback rate | selected |",
        "| --- | --- | --- | --- | --- | --- | --- | --- | --- |",
    ]
    for scenario in report.get("scenarios") or []:
        if not scenario.get("executed"):
            lines.append(
                f"| {scenario.get('name')} | {scenario.get('condition_kind')} "
                f"| not-executed | - | - | - | - | - | {scenario.get('skip_reason', '')} |"
            )
            continue
        for entry in scenario.get("strategies") or []:
            selected = ", ".join(
                f"{peer}={count}"
                for peer, count in sorted((entry.get("selected_peer_count") or {}).items())
            )
            lines.append(
                "| {name} | {kind} | {strategy} | {requests} | {avg:.2f} | {p95:.2f} "
                "| {fail:.1f}% | {fb:.1f}% | {selected} |".format(
                    name=scenario.get("name"),
                    kind=scenario.get("condition_kind"),
                    strategy=entry.get("strategy"),
                    requests=entry.get("requests", 0),
                    avg=entry.get("average_transfer_ms", 0.0),
                    p95=entry.get("p95_transfer_ms", 0.0),
                    fail=100.0 * float(entry.get("failure_rate", 0.0)),
                    fb=100.0 * float(entry.get("fallback_rate", 0.0)),
                    selected=selected or "none",
                )
            )
    lines += [
        "",
        "Every number above is read from the generated JSON/CSV artifacts.",
        "Charts are generated from the same files; no values are entered by hand.",
        "",
    ]
    target = outdir / "benchmark-summary.md"
    target.write_text("\n".join(lines), encoding="utf-8")
    print(f"wrote {target}")
    return target


def main() -> int:
    args = parse_args()
    json_path = Path(args.json)
    csv_path = Path(args.csv)
    outdir = Path(args.outdir)
    if not json_path.is_file():
        print(f"missing JSON report: {json_path}", file=sys.stderr)
        return 1
    if not csv_path.is_file():
        print(f"missing CSV report: {csv_path}", file=sys.stderr)
        return 1
    outdir.mkdir(parents=True, exist_ok=True)

    report = load_json(json_path)
    rows = load_csv(csv_path)
    if not rows:
        print("no decision rows available to plot", file=sys.stderr)
        return 1

    generated = [
        plot_average_time(report, outdir),
        plot_p95_time(report, outdir),
        plot_rates(report, outdir, "failure_rate", "benchmark-failure-rate.png",
                   "Transfer failure rate by scenario (measured)"),
        plot_rates(report, outdir, "fallback_rate", "benchmark-fallback-rate.png",
                   "Fallback rate by scenario (measured)"),
        plot_selection_distribution(report, outdir),
        plot_duration_by_scenario(report, rows, outdir),
    ]
    write_summary(report, rows, outdir)
    print(f"generated {len(generated)} charts from {len(rows)} decision rows")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
