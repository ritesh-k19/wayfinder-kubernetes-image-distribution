#!/usr/bin/env python3
"""Visualize the Wayfinder dynamic adaptation experiment.

This script reads the artifacts produced by the experiment runner:

    results/dynamic-experiment.json
    results/dynamic-experiment.csv

It never contains hardcoded measurements. Every value plotted comes from those
files. If a chart has no measured data it is still written, but it states that
no data was measured instead of drawing invented values.

Usage:
    python scripts/plot-experiment-results.py \
        --json results/dynamic-experiment.json \
        --csv results/dynamic-experiment.csv \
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

REQUIRED_CSV_COLUMNS = (
    "timestamp",
    "scenario",
    "condition_type",
    "selection_method",
    "selected_peer",
    "transfer_success",
    "transfer_total_duration_ms",
    "fallback",
    "registry_fallback",
    "peer_scores_json",
    "telemetry_json",
    "attempts_json",
)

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


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Plot measured Wayfinder dynamic experiment results."
    )
    parser.add_argument(
        "--json",
        default="results/dynamic-experiment.json",
        help="JSON report written by wayfinder-dynamic-experiment",
    )
    parser.add_argument(
        "--csv",
        default="results/dynamic-experiment.csv",
        help="CSV report written by wayfinder-dynamic-experiment",
    )
    parser.add_argument(
        "--outdir",
        default="results/plots",
        help="directory that receives the generated charts",
    )
    parser.add_argument(
        "--wayfinder-only",
        action="store_true",
        help="restrict plots to adaptive Wayfinder decisions",
    )
    return parser.parse_args()


def load_json(path: Path) -> dict:
    with path.open("r", encoding="utf-8") as handle:
        return json.load(handle)


def load_csv(path: Path) -> list[dict]:
    with path.open("r", encoding="utf-8", newline="") as handle:
        reader = csv.DictReader(handle)
        missing = [c for c in REQUIRED_CSV_COLUMNS if c not in (reader.fieldnames or [])]
        if missing:
            raise SystemExit(
                f"{path} is missing required columns: {', '.join(missing)}"
            )
        return list(reader)


def parse_timestamp(value: str) -> datetime:
    text = value.replace("Z", "+00:00")
    parsed = datetime.fromisoformat(text)
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed


def to_float(value: str) -> float | None:
    try:
        result = float(value)
    except (TypeError, ValueError):
        return None
    return result


def peer_colors(peers: list[str]) -> dict[str, str]:
    return {peer: PEER_COLORS[index % len(PEER_COLORS)] for index, peer in enumerate(peers)}


def save(fig, outdir: Path, name: str) -> Path:
    target = outdir / name
    fig.savefig(target, dpi=140, bbox_inches="tight")
    plt.close(fig)
    print(f"wrote {target}")
    return target


def no_data_figure(outdir: Path, name: str, reason: str):
    fig, ax = plt.subplots(figsize=(9, 4))
    ax.text(0.5, 0.5, f"No measured data\n{reason}", ha="center", va="center")
    ax.set_axis_off()
    return save(fig, outdir, name)


def plot_transfer_time(rows: list[dict], outdir: Path) -> Path:
    grouped: dict[str, list[float]] = defaultdict(list)
    for row in rows:
        duration = to_float(row["transfer_total_duration_ms"])
        if duration is None or duration <= 0:
            continue
        grouped[row["scenario"]].append(duration)

    if not grouped:
        return no_data_figure(
            outdir, "transfer-time-comparison.png", "no positive measured transfer durations"
        )

    order = list(grouped.keys())
    fig, ax = plt.subplots(figsize=(max(9, 1.6 * len(order)), 5))
    positions = range(len(order))
    # matplotlib renamed the boxplot tick label argument in 3.9.
    label_kwarg = (
        {"tick_labels": order}
        if tuple(int(part) for part in matplotlib.__version__.split(".")[:2]) >= (3, 9)
        else {"labels": order}
    )
    ax.boxplot(
        [grouped[scenario] for scenario in order],
        positions=positions,
        showmeans=True,
        medianprops={"color": "#d62728"},
        **label_kwarg,
    )
    ax.set_ylabel("measured transfer duration (ms, log scale)")
    ax.set_xlabel("scenario")
    ax.set_title("Transfer time comparison (measured HTTP transfers)")
    # A rate-limited scenario can be orders of magnitude slower than the rest,
    # so a log axis keeps every scenario readable without dropping data.
    ax.set_yscale("log")
    ax.yaxis.set_major_locator(MaxNLocator(nbins=8))
    for position, scenario in enumerate(order):
        values = grouped[scenario]
        ax.annotate(
            f"n={len(values)}\nmedian={sorted(values)[len(values) // 2]:.1f}ms",
            (position, max(values)),
            textcoords="offset points",
            xytext=(0, 6),
            ha="center",
            fontsize="x-small",
            color="#444444",
        )
    plt.setp(ax.get_xticklabels(), rotation=20, ha="right")
    fig.tight_layout()
    return save(fig, outdir, "transfer-time-comparison.png")


def plot_selection_over_time(rows: list[dict], outdir: Path) -> Path:
    events = []
    for row in rows:
        peer = row["selected_peer"]
        if not peer or not row["timestamp"]:
            continue
        events.append(
            (
                parse_timestamp(row["timestamp"]),
                peer,
                row["scenario"],
                row["selection_method"],
            )
        )
    if not events:
        return no_data_figure(outdir, "peer-selection-over-time.png", "no peer was selected")

    events.sort(key=lambda item: (item[0], item[3]))
    start = events[0][0]
    peers = sorted({event[1] for event in events})
    colors = peer_colors(peers)
    peer_index = {peer: index for index, peer in enumerate(peers)}
    markers = {"wayfinder": "o", "baseline-first": "s", "baseline-random": "^"}

    fig, ax = plt.subplots(figsize=(11, 4.8))
    # Dashed verticals mark scenario changes so the condition timeline is
    # readable without extra annotation.
    previous_scenario: str | None = None
    for stamp, _peer, scenario, _method in events:
        if previous_scenario is not None and scenario != previous_scenario:
            ax.axvline(
                (stamp - start).total_seconds(),
                color="#999999",
                linestyle="--",
                linewidth=0.8,
                alpha=0.7,
            )
        previous_scenario = scenario

    for stamp, peer, _scenario, method in events:
        ax.plot(
            (stamp - start).total_seconds(),
            peer_index[peer],
            marker=markers.get(method, "o"),
            markersize=6,
            color=colors[peer],
            linestyle="none",
        )

    # Legend: one entry per peer, one per selection method.
    for peer in peers:
        ax.plot([], [], marker="o", color=colors[peer], linestyle="none", label=peer)
    for method in sorted({event[3] for event in events}):
        ax.plot(
            [],
            [],
            marker=markers.get(method, "o"),
            color="#333333",
            linestyle="none",
            label=f"method: {method}",
        )

    ax.set_yticks(list(peer_index.values()))
    ax.set_yticklabels(peers)
    ax.set_ylim(-0.5, len(peers) - 0.5)
    ax.set_xlabel(f"seconds since first decision (UTC {start.isoformat()})")
    ax.set_ylabel("selected peer")
    ax.set_title("Peer selection over time (measured decisions; dashed = scenario change)")
    ax.legend(loc="upper right", fontsize="small", ncol=2)
    ax.grid(axis="x", alpha=0.3)
    fig.tight_layout()
    return save(fig, outdir, "peer-selection-over-time.png")


def plot_scores_over_time(report: dict, outdir: Path) -> Path:
    records = report.get("records") or []
    ordered = sorted(
        (r for r in records if r.get("timestamp")),
        key=lambda r: parse_timestamp(r["timestamp"]),
    )
    if not ordered:
        return no_data_figure(outdir, "peer-score-over-time.png", "no decisions recorded")

    base = parse_timestamp(ordered[0]["timestamp"])
    peers = sorted(
        {
            s["peer_id"]
            for r in ordered
            for s in (r.get("peer_scores") or [])
            if s.get("peer_id")
        }
    )
    if not peers:
        return no_data_figure(outdir, "peer-score-over-time.png", "no peer scores recorded")

    # One point per decision per peer. Ineligible peers become a gap so the
    # chart never draws an invented score for them.
    xs: list[float] = []
    series: dict[str, list[float]] = {peer: [] for peer in peers}
    ineligible_points = 0
    for record in ordered:
        stamp = parse_timestamp(record["timestamp"])
        xs.append((stamp - base).total_seconds())
        by_peer = {
            s["peer_id"]: s for s in (record.get("peer_scores") or []) if s.get("peer_id")
        }
        for peer in peers:
            score = by_peer.get(peer)
            if score is None or not score.get("eligible"):
                series[peer].append(float("nan"))
                ineligible_points += 1
            else:
                series[peer].append(float(score.get("total_score", 0.0)))

    colors = peer_colors(peers)
    fig, ax = plt.subplots(figsize=(11, 4.8))
    for peer in peers:
        ax.plot(xs, series[peer], marker="o", markersize=4, label=peer, color=colors[peer])

    ax.set_xlabel(f"seconds since first decision (UTC {base.isoformat()})")
    ax.set_ylabel("scoring-engine total score (lower is better)")
    ax.set_title("Peer score over time (existing scoring engine)", pad=22)
    subtitle = "eligible peers only; gaps = peer not eligible"
    if ineligible_points:
        subtitle += f" ({ineligible_points} ineligible decision-peer pairs)"
    ax.text(
        0.5,
        1.01,
        subtitle,
        transform=ax.transAxes,
        ha="center",
        va="bottom",
        fontsize="small",
        color="#555555",
    )
    ax.legend(loc="best", fontsize="small")
    ax.grid(alpha=0.3)
    fig.tight_layout()
    return save(fig, outdir, "peer-score-over-time.png")


def plot_failures(rows: list[dict], outdir: Path) -> Path:
    stats: dict[str, dict[str, int]] = defaultdict(
        lambda: {"failed_transfers": 0, "failed_attempts": 0, "fallbacks": 0, "registry_fallbacks": 0, "total": 0}
    )
    for row in rows:
        bucket = stats[row["scenario"]]
        bucket["total"] += 1
        if row["transfer_success"].lower() != "true":
            bucket["failed_transfers"] += 1
        try:
            attempts = json.loads(row.get("attempts_json") or "[]")
        except json.JSONDecodeError:
            attempts = []
        bucket["failed_attempts"] += sum(
            1 for attempt in attempts if not attempt.get("success")
        )
        if row["fallback"].lower() == "true":
            bucket["fallbacks"] += 1
        if row["registry_fallback"].lower() == "true":
            bucket["registry_fallbacks"] += 1

    if not stats:
        return no_data_figure(outdir, "failures-and-fallbacks.png", "no decisions recorded")

    order = list(stats.keys())
    series = {
        "failed transfers": [stats[s]["failed_transfers"] for s in order],
        "failed attempts": [stats[s]["failed_attempts"] for s in order],
        "fallbacks": [stats[s]["fallbacks"] for s in order],
        "registry fallbacks": [stats[s]["registry_fallbacks"] for s in order],
    }
    if not any(any(values) for values in series.values()):
        fig, ax = plt.subplots(figsize=(8, 3.5))
        ax.text(
            0.5,
            0.5,
            "No failures or fallbacks were measured in this run",
            ha="center",
            va="center",
            fontsize=12,
        )
        ax.set_axis_off()
        fig.tight_layout()
        return save(fig, outdir, "failures-and-fallbacks.png")

    width = 0.2
    fig, ax = plt.subplots(figsize=(max(10, 1.6 * len(order)), 5))
    for index, (label, values) in enumerate(series.items()):
        offsets = [value + (index - 1.5) * width for value in range(len(order))]
        ax.bar(offsets, values, width=width, label=label)
    ax.set_xticks(range(len(order)))
    ax.set_xticklabels(order, rotation=20, ha="right")
    ax.set_ylabel("measured event count")
    ax.set_title("Failures and fallbacks (measured)")
    ax.legend(loc="best", fontsize="small")
    ax.grid(axis="y", alpha=0.3)
    fig.tight_layout()
    return save(fig, outdir, "failures-and-fallbacks.png")


def write_summary(report: dict, rows: list[dict], outdir: Path) -> Path:
    summary = report.get("summary", {})
    experiment_id = report.get("experiment_id", "unknown")
    lines = [
        "# Dynamic experiment plot summary",
        "",
        f"- experiment_id: `{experiment_id}`",
        f"- generated_at: `{report.get('generated_at', 'unknown')}`",
        f"- image: `{report.get('image_file', 'unknown')}`",
        f"- image size bytes: `{report.get('image_size_bytes', 'unknown')}`",
        f"- image sha256: `{report.get('image_sha256', 'unknown')}`",
        f"- decisions in CSV: `{len(rows)}`",
        f"- decisions in JSON: `{len(report.get('records') or [])}`",
        "",
        "## Reported summary (from the experiment JSON)",
        "",
        "```json",
        json.dumps(summary, indent=2, sort_keys=True),
        "```",
        "",
        "## Conditions as recorded by the runner",
        "",
        "| condition | type | peer | executed | restored | note |",
        "| --- | --- | --- | --- | --- | --- |",
    ]
    for condition in report.get("conditions") or []:
        restored = condition.get("restored_at") or ""
        note = (condition.get("execution_note") or "").replace("|", "\\|")
        lines.append(
            "| {name} | {type} | {peer} | {executed} | {restored} | {note} |".format(
                name=condition.get("name", ""),
                type=condition.get("type", ""),
                peer=condition.get("peer_id", "") or "-",
                executed=condition.get("executed", ""),
                restored="yes" if restored else "no",
                note=note,
            )
        )
    lines += [
        "",
        "Charts are generated directly from the JSON/CSV artifacts; no values",
        "are entered by hand.",
        "",
    ]
    target = outdir / "summary.md"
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
    if args.wayfinder_only:
        rows = [row for row in rows if row["selection_method"] == "wayfinder"]
    if not rows:
        print("no decision rows available to plot", file=sys.stderr)
        return 1

    generated = [
        plot_transfer_time(rows, outdir),
        plot_selection_over_time(rows, outdir),
        plot_scores_over_time(report, outdir),
        plot_failures(rows, outdir),
    ]
    write_summary(report, rows, outdir)
    print(f"generated {len(generated)} charts from {len(rows)} decision rows")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
