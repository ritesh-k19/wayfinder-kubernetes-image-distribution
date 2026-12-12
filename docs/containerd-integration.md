# Wayfinder and containerd: automatic peer-to-peer image distribution

This document describes how a **normal Kubernetes image pull** reaches Wayfinder,
how a peer is selected, how the image is transferred and verified, and how the
registry fallback works. It is the companion to `architecture.md`, which
describes the scoring engine and the general layering.

Everything here is implemented and has been run end to end on a three-node Kind
cluster. Where something is a prototype limitation rather than a feature, it says
so.

---

## 1. The path a pull takes

```
kubectl apply
      │
      ▼
Kubernetes scheduler / kubelet
      │
      ▼
CRI  (PullImage)
      │
      ▼
containerd
      │
      │  resolves the reference's registry host: wayfinder.local:8080
      │  reads /etc/containerd/certs.d/wayfinder.local:8080/hosts.toml
      │  →  server = "http://127.0.0.1:8080"
      ▼
Wayfinder agent on that node   (the node's own agent, on loopback)
      │
      │  GET /v2/<repo>/manifests/<ref>
      │      │
      │      ├─ already in the local content store?  ──► serve it, no network
      │      │
      │      └─ cache miss
      │             │
      │             ▼
      │        PeerTable.PeersWithContentImage(ref)
      │             │   only peers that advertised the image as verified content
      │             ▼
      │        scoring.Engine.SelectBestPeer(...)     ◄── unchanged algorithm
      │             │   lowest score among eligible peers
      │             ▼
      │        ImagePuller tries candidates in ascending score order
      │             │   importer.Import(source = peer, reference pinned to digest)
      │             │       manifest by digest → SHA-256 verified
      │             │       config            → SHA-256 verified
      │             │       every layer       → SHA-256 verified
      │             │   on any failure: next peer
      │             ▼
      │        still nothing?  → import from the configured upstream registry
      │
      ▼
containerd receives the manifest and blobs, verifies them itself,
unpacks, and starts the container
```

The important property: **containerd does not know Wayfinder exists.** It performs
an ordinary pull against an ordinary OCI endpoint. The peer selection happens
inside the agent, on the miss path, and only when containerd actually asks for
content. Nothing calls `/select-peer` or `/pull-image` in this flow; those remain
available for inspection and for the scripted demonstrations.

---

## 2. Why this integration shape

The requirement was to make the *normal* containerd pull path reach Wayfinder
without a containerd plugin and without a second implementation. Three mechanisms
were considered.

### Considered: a containerd resolver / CRI plugin

A custom containerd plugin would sit inside containerd and own resolution. It is
the "purest" integration, and it was rejected for this milestone:

* A containerd Go plugin is a separate module with its own `go.mod`, built against
  containerd's internal APIs, and loaded by containerd at start. That is a large,
  version-locked surface that this prototype cannot maintain.
* containerd 2.3.4's CRI image service is not a stable public extension point for
  third-party resolution; the supported surfaces are the registry host
  configuration and proxy plugins.
* It would have meant a second place where images are verified and stored, i.e. a
  second content store, which the project explicitly rules out.

### Considered: a transparent redirect of an existing registry host

Making, say, `docker.io` resolve to Wayfinder would be genuinely transparent, but
it requires either a proxy in front of the real registry or mutating the node's
resolver. Both are global changes to every image on the node, including images
Kubernetes itself needs, and they make failure catastrophic: a broken Wayfinder
would break unrelated pulls. It also cannot be scoped per workload.

### Chosen: pull-through on miss, behind the standard mirror mechanism

Wayfinder's agent already serves its verified content store over the OCI
distribution protocol (it mounts the same `internal/oci/registry` handler the
standalone `wayfinder-registry` binary uses). The integration adds exactly one
behaviour to that endpoint: **on a manifest miss, obtain the image first.**

This is chosen because:

1. **It reuses every existing component.** Peer discovery, the peer table, the
   scoring engine, `ImagePuller`, the importer, the content store and the OCI
   handler are all reused as-is. The scoring algorithm is untouched; nothing
   re-ranks, re-weights or re-filters.
2. **It is the smallest thing that works.** One wrapper handler, one route, and
   containerd configuration that is the documented `certs.d` mirror mechanism.
3. **It degrades safely.** If Wayfinder cannot supply an image, the agent falls
   back to the configured upstream registry and, failing that, returns the normal
   OCI error so containerd's own mirror configuration still applies.
4. **It is honest.** Wayfinder is an intermediary registry/mirror. It does not
   intercept CRI, and a workload must name the Wayfinder host to be routed through
   it. This is stated in the response bodies and in the logs.

---

## 3. The containerd configuration

containerd 2.x reads per-registry configuration from
`/etc/containerd/certs.d/<host>:<port>/hosts.toml`, but **only** when
`config_path` is set. In 2.x it is empty by default, so it must be set explicitly.
Both facts were verified against the containerd in this cluster (2.3.4), not
assumed.

`scripts/configure-wayfinder-containerd.ps1` applies all of this to every node and
is idempotent. It performs, per node:

**1. A stable name for the node's own agent.**

The agent runs with `hostNetwork: true` and binds the node's loopback on port
8080, so it is reachable as `127.0.0.1:8080` from containerd on that node. A
portable reference needs a name, and a node IP would change whenever Kind is
recreated, so:

```
127.0.0.1 wayfinder.local      # appended to the node's /etc/hosts
```

**2. The mirror configuration.**

`/etc/containerd/certs.d/wayfinder.local:8080/hosts.toml`:

```toml
server = "http://127.0.0.1:8080"

[host."http://127.0.0.1:8080"]
  capabilities = ["pull", "resolve"]
```

**3. `config_path`**, appended at most once to `/etc/containerd/config.toml`:

```toml
[plugins."io.containerd.cri.v1.images".registry]
  config_path = "/etc/containerd/certs.d"
```

The agent's own configuration is unchanged apart from the content store it
already had:

| Variable | Meaning |
|---|---|
| `WAYFINDER_CONTENT_ROOT` | per-node content store directory |
| `WAYFINDER_IMAGE_SOURCE` | upstream registry used to seed, and the registry fallback |
| `WAYFINDER_IMAGE_SOURCE_SCHEME` | `http` for a plaintext mirror |

A workload therefore pulls through Wayfinder by naming the host:

```yaml
image: wayfinder.local:8080/library/nginx:latest
```

---

## 4. How peer selection happens

Selection is `internal/agent`'s existing `SelectPeerForImage`, unchanged since it
was built:

1. `PeerTable.PeersWithContentImage(ref)` returns only peers whose most recent
   `/images` poll advertised the image **as verified Wayfinder content**. A peer
   that never advertised, advertised nothing, or advertised an incomplete record
   is not a candidate. The kubelet's own image inventory is deliberately *not*
   treated as proof.
2. Those candidates are converted into `models.PeerSnapshot` values using the
   real telemetry the agent already collects: measured inter-agent HTTP RTT,
   kubelet CPU and memory percent, active transfer count, locality, and health.
3. `scoring.Engine.SelectBestPeer` applies its image and health gates, normalises
   the factors, applies the configured weights and health penalty, and picks the
   lowest score. **The engine is not modified, reimplemented or re-weighted.**

The agent's `/v2/` endpoint never chooses a peer itself; it delegates the entire
decision to the engine and then only fetches.

### Eligibility, demonstrated

A node with excellent conditions but no copy of the image is never selected, and
never even appears as a candidate. This is verified both in unit tests and live:
the control-plane node, which is the lowest-latency peer by construction, is
absent from the candidate list for an image it does not hold.

---

## 5. How images are transferred, and digest verification

`ImagePuller` tries candidates in ascending score order. For each candidate it
calls the existing `internal/oci/importer` with the reference **pinned to the
manifest digest that peer advertised**, so a peer cannot satisfy a request with a
different manifest behind the same tag.

For every object:

* the manifest is requested **by digest** and its SHA-256 is compared to the
  expected digest *before* it is parsed, so unverified bytes are never
  interpreted;
* the config blob and every layer are streamed, hashed while being read, and
  compared to the digest in the descriptor;
* a mismatch is rejected and the next peer is tried;
* nothing is written except through `content.Store.PutVerified`, which is the only
  write path and refuses a digest mismatch;
* blobs already present and verifying are reused rather than re-downloaded.

No peer is reported as successful on the strength of an HTTP 200 alone. A
connection failure, a 404, a truncated body, a wrong manifest, a wrong config, a
wrong layer and an oversized body all produce a failed attempt and a move to the
next candidate.

---

## 6. Registry fallback

If no peer can supply the image, the agent imports it from its configured
upstream registry using the same importer, and serves it from then on. The log
distinguishes the two cases explicitly:

```json
{"msg":"image served from wayfinder peer","image":"prometheus/busybox:latest",
 "image_source":"wayfinder_peer","selected_peer":"wayfinder-worker",
 "manifest_digest":"sha256:267c901b…","attempts":1,"bytes":1126008}

{"msg":"image served from upstream registry after peer distribution failed",
 "image":"library/nginx:latest","image_source":"upstream_registry",
 "upstream":"http://host.docker.internal:5001",
 "manifest_digest":"sha256:9c0f39aa…",
 "peer_failure_reason":"no peer advertises library/nginx:latest as verified Wayfinder content"}
```

`image_source` is one of `local_content`, `wayfinder_peer` or
`upstream_registry`. That is the measurement that shows whether Wayfinder is
actually reducing registry dependence: an image served as `wayfinder_peer` was
obtained from a peer, and an image served as `upstream_registry` was not.

If neither peers nor the upstream can supply it, the agent returns the ordinary
OCI `MANIFEST_UNKNOWN` error, so any further mirror fallback containerd itself is
configured with still applies. Wayfinder never claims success it did not achieve.

---

## 7. Reproducing the demonstration

Prerequisites: Docker Desktop, `kind`, `kubectl`, and the existing three-node
`wayfinder` cluster.

```powershell
# 1. Build and load the agent image
docker build -t wayfinder-agent:dev .
kind load docker-image wayfinder-agent:dev --name wayfinder
kubectl -n wayfinder rollout restart daemonset/wayfinder-agent
kubectl -n wayfinder rollout status daemonset/wayfinder-agent --timeout=180s

# 2. Point every node's containerd at that node's Wayfinder agent
powershell -ExecutionPolicy Bypass -File scripts/configure-wayfinder-containerd.ps1

# 3. Seed two nodes with a real image, leaving the third empty.
#    The script does this and then runs the whole end-to-end proof.
powershell -ExecutionPolicy Bypass -File scripts/demo-peer-distribution.ps1

# 4. Failure and registry-fallback proofs
powershell -ExecutionPolicy Bypass -File scripts/demo-failure-fallback.ps1
```

`scripts/demo-peer-distribution.ps1` seeds `wayfinder-worker` and
`wayfinder-worker2` from an upstream registry, asserts that
`wayfinder-control-plane` holds nothing, then applies a pod. Nothing in the script
calls a Wayfinder API to move the image.

Inspecting the result by hand:

```powershell
# what each node holds
kubectl -n wayfinder port-forward pod/<agent-pod> 8080:8080
#   then, in another shell:
curl http://127.0.0.1:8080/images

# what Wayfinder decided, and why
curl "http://127.0.0.1:8080/select-peer?image=prometheus/busybox:latest&source=content"

# where an image came from
kubectl -n wayfinder logs pod/<agent-pod> | Select-String 'image served from'
```

### Reproducing peer failure

```bash
# make the top-ranked peer unreachable, on that node only
docker exec <peer-node> iptables -I INPUT -p tcp --dport 8080 -j REJECT --reject-with tcp-reset
# ... apply the pod, and observe two attempts with the second succeeding ...
# ... then restore:
docker exec <peer-node> iptables -D INPUT -p tcp --dport 8080 -j REJECT --reject-with tcp-reset
```

Blocking port 8080 only affects the agent's OCI endpoint; the node's kubelet and
containerd keep working, so the cluster stays healthy during the experiment.

Latency can be degraded per node with the mechanism the project already uses for
experiments:

```bash
docker exec <peer-node> tc qdisc add dev eth0 root netem delay 60ms
docker exec <peer-node> tc qdisc del dev eth0 root
```

Note that on a Kind cluster all nodes share one Docker/WSL2 host, so CPU load on
one node is visible on the others and cannot isolate a single peer. Per-node
network delay *is* isolated and is the better fault to inject.

---

## 8. Prototype limitations

These are real and are not worked around in the implementation.

1. **Mirror, not interception.** A workload must name `wayfinder.local:8080` to be
   routed through Wayfinder. Images pulled from any other registry go straight
   there. Making this fully transparent would require either a containerd plugin
   or a global redirect of an existing registry host, both rejected above.
2. **The agent is the registry.** Each node serves only its own content store, so
   a workload scheduled on a node that has never seen an image will fetch it from
   a peer on first use. There is no cross-node prefetch or cache warming.
3. **Single-platform images only.** A multi-platform image index is reported as
   unsupported rather than resolved to a platform manifest. The importer asks only
   for manifest media types, so a registry that can serve a platform manifest
   directly does so, but an image published *only* as an index cannot be used.
4. **No registry authentication.** The importer speaks plain HTTP. Public
   registries that require a token challenge, such as Docker Hub and GHCR, cannot
   be used as a seed or fallback without adding the token flow. The mirror used
   here is anonymous.
5. **The content store is an `emptyDir`.** Content survives a container restart
   but not pod deletion. A `hostPath` mount is the production change; the node
   would then keep a real cache.
6. **Sequential fallback.** Candidates are tried one at a time. With a slow first
   peer this adds latency that parallel racing would avoid.
7. **The agent address is the node's loopback**, which is why a stable
   `/etc/hosts` name is required. In a cluster where the agent is not co-located
   with the runtime, a Service or a node-port would be needed instead.
8. **No authentication or TLS on the agent's OCI endpoint.** It is read-only and
   bound to loopback on each node, which is appropriate for a local Kind
   prototype and not for a shared environment.
9. **Observability is logs and API responses.** No new Prometheus metrics were
   added, because `internal/observability/contract_test.go` requires every
   registered metric to appear in the Grafana dashboard, and adding dashboard
   panels was out of scope. The `image_source` field in the logs is the current
   substitute for a registry-dependence metric.
