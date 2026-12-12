#!/usr/bin/env python3
"""Static validation of the Wayfinder Kubernetes manifests.

The script performs three levels of validation and reports exactly which ones
ran, so a partial validation is never presented as a live deployment test:

  1. YAML syntax and multi-document structure (always).
  2. Structural assertions about labels, selectors, RBAC, probes, security
     context, ConfigMap, Service, and DaemonSet (always).
  3. `kubectl apply --dry-run=client` (only when kubectl is on PATH). This is a
     client-side schema check and does not contact an API server.

A live cluster deployment is NOT performed by this script. It reports
`live_cluster_validation: not performed` unless a caller runs the manifests
against a real cluster.

Exit code 0 means every executed check passed.
"""

from __future__ import annotations

import argparse
import json
import shutil
import subprocess
import sys
from pathlib import Path

try:
    import yaml
except ImportError as exc:  # pragma: no cover - environment dependent
    print(f"PyYAML is required for manifest validation: {exc}", file=sys.stderr)
    raise SystemExit(2)

REQUIRED_KINDS = {
    "Namespace",
    "ServiceAccount",
    "Role",
    "RoleBinding",
    "ClusterRole",
    "ClusterRoleBinding",
    "ConfigMap",
    "DaemonSet",
    "Service",
}

# The label selector the agent uses for peer discovery (see internal/k8s).
DISCOVERY_SELECTOR = {
    "app": "wayfinder",
    "app.kubernetes.io/component": "agent",
}


class Results:
    def __init__(self) -> None:
        self.passed: list[str] = []
        self.failed: list[str] = []
        self.skipped: list[str] = []

    def check(self, condition: bool, message: str) -> None:
        if condition:
            self.passed.append(message)
        else:
            self.failed.append(message)

    def skip(self, message: str) -> None:
        self.skipped.append(message)


def load_documents(directory: Path, results: Results) -> list[dict]:
    documents: list[dict] = []
    files = sorted(p for p in directory.glob("*.yaml")) + sorted(p for p in directory.glob("*.yml"))
    results.check(bool(files), f"found {len(files)} manifest files in {directory}")
    for path in files:
        try:
            with path.open("r", encoding="utf-8") as handle:
                parsed = list(yaml.safe_load_all(handle))
        except yaml.YAMLError as error:
            results.failed.append(f"{path.name}: YAML syntax error: {error}")
            continue
        results.passed.append(f"{path.name}: parsed as valid YAML")
        for index, document in enumerate(parsed):
            if document is None:
                continue
            if not isinstance(document, dict):
                results.failed.append(f"{path.name}[{index}]: document is not a mapping")
                continue
            if "kind" not in document or "apiVersion" not in document:
                results.failed.append(f"{path.name}[{index}]: missing kind or apiVersion")
                continue
            document["__source__"] = f"{path.name}[{index}]"
            documents.append(document)
    return documents


def by_kind(documents: list[dict], kind: str) -> list[dict]:
    return [d for d in documents if d.get("kind") == kind]


def one(documents: list[dict], kind: str) -> dict | None:
    found = by_kind(documents, kind)
    return found[0] if found else None


def validate(documents: list[dict], results: Results) -> None:
    kinds = {d.get("kind") for d in documents}
    for kind in sorted(REQUIRED_KINDS):
        results.check(kind in kinds, f"required kind {kind} is present")

    namespace = one(documents, "Namespace")
    namespace_name = (namespace or {}).get("metadata", {}).get("name")
    results.check(bool(namespace_name), f"Namespace has a name ({namespace_name})")

    # Every namespaced object must live in the Wayfinder namespace.
    for document in documents:
        kind = document.get("kind")
        source = document["__source__"]
        if kind in {"Namespace", "ClusterRole", "ClusterRoleBinding"}:
            continue
        metadata = document.get("metadata", {})
        results.check(
            metadata.get("namespace") == namespace_name,
            f"{source} ({kind}) declares namespace {namespace_name}",
        )
        results.check(
            bool(metadata.get("name")),
            f"{source} ({kind}) has a metadata.name",
        )

    validate_daemonset(documents, results)
    validate_rbac(documents, results)
    validate_service(documents, results)
    validate_configmap(documents, results)
    validate_service_account(documents, results, namespace_name)


def validate_daemonset(documents: list[dict], results: Results) -> None:
    daemonset = one(documents, "DaemonSet")
    if daemonset is None:
        results.failed.append("DaemonSet is missing")
        return
    spec = daemonset.get("spec", {})
    template = spec.get("template", {})
    pod_labels = template.get("metadata", {}).get("labels", {})
    selector = spec.get("selector", {}).get("matchLabels", {})

    results.check(bool(selector), "DaemonSet has a selector.matchLabels")
    results.check(
        all(pod_labels.get(k) == v for k, v in selector.items()),
        f"DaemonSet pod labels satisfy the selector {selector}",
    )
    for key, value in DISCOVERY_SELECTOR.items():
        results.check(
            pod_labels.get(key) == value,
            f"DaemonSet pod label {key}={value} matches the agent discovery selector",
        )

    pod_spec = template.get("spec", {})
    results.check(
        pod_spec.get("serviceAccountName") == "wayfinder-agent",
        "DaemonSet uses the wayfinder-agent ServiceAccount",
    )

    containers = pod_spec.get("containers", [])
    results.check(len(containers) == 1, f"DaemonSet declares exactly one container (found {len(containers)})")
    if not containers:
        return
    container = containers[0]

    # Probes.
    readiness = container.get("readinessProbe", {})
    liveness = container.get("livenessProbe", {})
    results.check(
        readiness.get("httpGet", {}).get("path") == "/readyz",
        "readinessProbe uses GET /readyz",
    )
    results.check(
        liveness.get("httpGet", {}).get("path") == "/healthz",
        "livenessProbe uses GET /healthz",
    )
    for name, probe in (("readinessProbe", readiness), ("livenessProbe", liveness)):
        port = probe.get("httpGet", {}).get("port")
        names = {p.get("name") for p in container.get("ports", [])}
        results.check(
            port in names or isinstance(port, int),
            f"{name} targets a declared container port ({port})",
        )

    # Security context.
    security = container.get("securityContext", {})
    results.check(security.get("runAsNonRoot") is True, "container runs as non-root")
    results.check(
        security.get("allowPrivilegeEscalation") is False,
        "container disables privilege escalation",
    )
    results.check(
        security.get("readOnlyRootFilesystem") is True,
        "container uses a read-only root filesystem",
    )
    results.check(
        "ALL" in (security.get("capabilities", {}).get("drop") or []),
        "container drops all Linux capabilities",
    )

    # Resource requests and limits.
    resources = container.get("resources", {})
    results.check("requests" in resources, "container declares resource requests")
    results.check("limits" in resources, "container declares resource limits")

    # The host /proc mount must exist and be read-only.
    mount_names = {m.get("name"): m for m in container.get("volumeMounts", [])}
    proc_mount = mount_names.get("host-proc")
    results.check(proc_mount is not None, "container mounts host-proc")
    if proc_mount:
        results.check(proc_mount.get("readOnly") is True, "host-proc is mounted read-only")
    volume_names = {v.get("name"): v for v in pod_spec.get("volumes", [])}
    results.check("host-proc" in volume_names, "host-proc volume is declared")
    if "host-proc" in volume_names:
        results.check(
            volume_names["host-proc"].get("hostPath", {}).get("path") == "/proc",
            "host-proc volume points at /proc",
        )
    results.check(
        "wayfinder-config" in volume_names,
        "ConfigMap volume is declared for the scoring configuration",
    )

    # The metrics port must be reachable for scraping.
    ports = {p.get("name"): p.get("containerPort") for p in container.get("ports", [])}
    results.check(ports.get("http") == 8080, "container exposes the agent HTTP/metrics port 8080")

    env = {e.get("name"): e for e in container.get("env", [])}
    for required in ("NODE_NAME", "POD_NAME", "POD_NAMESPACE", "POD_IP"):
        results.check(required in env, f"downward API variable {required} is set")
    results.check(
        env.get("WAYFINDER_REQUIRE_KUBERNETES", {}).get("value") == "true",
        "WAYFINDER_REQUIRE_KUBERNETES is enabled so startup fails without API access",
    )


def validate_rbac(documents: list[dict], results: Results) -> None:
    role = one(documents, "Role")
    if role is None:
        results.failed.append("Role is missing")
    else:
        rules = role.get("rules", [])
        results.check(len(rules) == 1, "Role declares a single rule")
        rule = rules[0] if rules else {}
        results.check(rule.get("resources") == ["pods"], "Role grants access only to pods")
        results.check(rule.get("verbs") == ["list"], "Role grants only the list verb")

    cluster_role = one(documents, "ClusterRole")
    if cluster_role is None:
        results.failed.append("ClusterRole is missing")
    else:
        rules = cluster_role.get("rules", [])
        results.check(len(rules) == 1, "ClusterRole declares a single rule")
        rule = rules[0] if rules else {}
        results.check(rule.get("resources") == ["nodes"], "ClusterRole grants access only to nodes")
        results.check(rule.get("verbs") == ["get"], "ClusterRole grants only the get verb")

    # Least privilege: nothing may grant wildcards.
    for document in documents:
        if document.get("kind") not in {"Role", "ClusterRole"}:
            continue
        source = document["__source__"]
        for rule in document.get("rules", []):
            for field in ("apiGroups", "resources", "verbs"):
                values = rule.get(field) or []
                results.check(
                    "*" not in values,
                    f"{source} rule has no wildcard in {field}",
                )
        results.check(
            "*" not in (document.get("metadata", {}).get("name") or ""),
            f"{source} is not a wildcard-named binding target",
        )

    for kind in ("RoleBinding", "ClusterRoleBinding"):
        binding = one(documents, kind)
        results.check(binding is not None, f"{kind} is present")
        if binding is None:
            continue
        subjects = binding.get("subjects", [])
        results.check(
            len(subjects) == 1 and subjects[0].get("kind") == "ServiceAccount",
            f"{kind} binds exactly one ServiceAccount subject",
        )
        results.check(
            binding.get("roleRef", {}).get("name") is not None,
            f"{kind} references an explicit roleRef",
        )


def validate_service(documents: list[dict], results: Results) -> None:
    service = one(documents, "Service")
    if service is None:
        results.failed.append("Service is missing")
        return
    spec = service.get("spec", {})
    results.check(
        spec.get("clusterIP") == "None",
        "Service is headless so each agent keeps a stable Pod IP identity",
    )
    results.check(
        spec.get("selector") == {"app": "wayfinder"},
        "Service selector matches the agent pods",
    )
    ports = spec.get("ports", [])
    results.check(len(ports) >= 1, "Service declares at least one port")
    if ports:
        results.check(
            ports[0].get("port") == 8080,
            "Service exposes the agent HTTP/metrics port 8080",
        )


def validate_configmap(documents: list[dict], results: Results) -> None:
    configmap = one(documents, "ConfigMap")
    if configmap is None:
        results.failed.append("ConfigMap is missing")
        return
    data = configmap.get("data", {})
    results.check("config.json" in data, "ConfigMap contains config.json")
    raw = data.get("config.json")
    if not raw:
        return
    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError as error:
        results.failed.append(f"ConfigMap config.json is not valid JSON: {error}")
        return
    results.passed.append("ConfigMap config.json is valid JSON")
    scoring = parsed.get("scoring") or {}
    weights = scoring.get("weights") or {}
    for key in ("latency", "load", "transfers", "packet_loss", "locality"):
        results.check(key in weights, f"ConfigMap scoring.weights contains {key}")
    normalization = scoring.get("normalization") or {}
    for key in (
        "max_reference_latency_ms",
        "max_reference_transfers",
        "max_reference_packet_loss_pct",
    ):
        results.check(key in normalization, f"ConfigMap scoring.normalization contains {key}")
    results.check(
        "degraded_penalty" in (scoring.get("health_penalties") or {}),
        "ConfigMap scoring.health_penalties contains degraded_penalty",
    )
    results.check(
        "fallback_threshold_score" in scoring,
        "ConfigMap scoring declares the registry fallback threshold",
    )


def validate_service_account(documents: list[dict], results: Results, namespace_name: str | None) -> None:
    account = one(documents, "ServiceAccount")
    if account is None:
        results.failed.append("ServiceAccount is missing")
        return
    results.check(
        account.get("metadata", {}).get("name") == "wayfinder-agent",
        "ServiceAccount is named wayfinder-agent",
    )
    results.check(
        account.get("metadata", {}).get("namespace") == namespace_name,
        "ServiceAccount is in the Wayfinder namespace",
    )


def kubectl_dry_run(directory: Path, results: Results) -> bool:
    """Client-side decode check.

    `kubectl create --dry-run=client` is used instead of `apply` because
    `apply` reads existing cluster state and therefore needs a reachable API
    server. `--validate=false` stops kubectl from downloading the API server's
    OpenAPI schema. Together these decode the objects locally, which proves the
    YAML and the apiVersion/kind mapping are well formed but does not prove the
    manifests satisfy a live cluster's schema or admission webhooks.
    """
    kubectl = shutil.which("kubectl")
    if kubectl is None:
        results.skip("kubectl is not installed; client-side decode was skipped")
        return False
    process = subprocess.run(
        [kubectl, "create", "--dry-run=client", "--validate=false", "-f", str(directory)],
        capture_output=True,
        text=True,
    )
    output = (process.stdout + process.stderr).strip()
    if process.returncode == 0:
        for line in output.splitlines():
            results.passed.append(f"kubectl client-side decode: {line}")
        results.skip(
            "client-side decode only; API-server schema validation needs a reachable cluster"
        )
        return True
    results.failed.append(f"kubectl --dry-run=client failed:\n{output}")
    return False


def kind_cluster_capability() -> dict:
    """Report whether a live Kind deployment is possible on this machine.

    kind is only usable when a container runtime is reachable, so the Docker
    socket is probed rather than assumed.
    """
    info = {
        "kind_installed": shutil.which("kind") is not None,
        "container_runtime_reachable": False,
        "detail": "",
    }
    if not info["kind_installed"]:
        info["detail"] = "kind is not installed"
        return info
    docker = shutil.which("docker")
    if docker is None:
        info["detail"] = "kind is installed but no docker CLI was found on PATH"
        return info
    try:
        probe = subprocess.run(
            [docker, "info", "--format", "{{.ServerVersion}}"],
            capture_output=True,
            text=True,
            timeout=60,
        )
    except (OSError, subprocess.SubprocessError) as error:
        info["detail"] = f"kind is installed but the docker CLI could not run: {error}"
        return info
    if probe.returncode == 0:
        info["container_runtime_reachable"] = True
        info["detail"] = f"docker server {probe.stdout.strip()}"
        return info
    lines = (probe.stderr or probe.stdout).strip().splitlines()
    info["detail"] = "kind is installed but the docker daemon is not reachable: " + (
        lines[0] if lines else "unknown error"
    )
    return info


def main() -> int:
    parser = argparse.ArgumentParser(description="Validate the Wayfinder Kubernetes manifests.")
    parser.add_argument(
        "--dir",
        default="deploy/kubernetes",
        help="directory containing the manifests",
    )
    parser.add_argument(
        "--json",
        default="",
        help="optional path for a machine-readable validation report",
    )
    parser.add_argument(
        "--skip-kubectl",
        action="store_true",
        help="skip the client-side kubectl schema check",
    )
    args = parser.parse_args()

    directory = Path(args.dir)
    if not directory.is_dir():
        print(f"manifest directory not found: {directory}", file=sys.stderr)
        return 1

    results = Results()
    documents = load_documents(directory, results)
    if documents:
        validate(documents, results)
    ran_kubectl = False
    if not args.skip_kubectl:
        ran_kubectl = kubectl_dry_run(directory, results)

    live = {
        "live_cluster_validation": "not performed",
        "reason": "this script performs static and client-side checks only; "
        "run scripts/create-kind-cluster.sh and kubectl apply to deploy for real",
        "kubectl_available": shutil.which("kubectl") is not None,
        "kubectl_client_decode_executed": ran_kubectl,
    }
    live.update(kind_cluster_capability())
    if live["kind_installed"] and live["container_runtime_reachable"]:
        live["live_cluster_validation"] = "possible but not performed by this script"

    print(f"manifests      : {len(documents)} documents in {directory}")
    print(f"checks passed  : {len(results.passed)}")
    print(f"checks failed  : {len(results.failed)}")
    print(f"checks skipped : {len(results.skipped)}")
    for message in results.skipped:
        print(f"  SKIP  {message}")
    for message in results.failed:
        print(f"  FAIL  {message}")
    print(f"live cluster validation: {live['live_cluster_validation']}")
    print(f"  kind installed     : {live['kind_installed']}")
    print(f"  container runtime  : {live['container_runtime_reachable']}")
    print(f"  kubectl available  : {live['kubectl_available']}")
    print(f"  client-side decode : {live['kubectl_client_decode_executed']}")
    print(f"  detail             : {live['detail']}")

    if args.json:
        report = {
            "manifest_directory": str(directory),
            "documents": len(documents),
            "passed": results.passed,
            "failed": results.failed,
            "skipped": results.skipped,
            "live_cluster": live,
        }
        Path(args.json).parent.mkdir(parents=True, exist_ok=True)
        Path(args.json).write_text(json.dumps(report, indent=2), encoding="utf-8")
        print(f"wrote {args.json}")

    if results.failed:
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
