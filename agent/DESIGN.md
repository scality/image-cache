# image-cache-agent design

The image-cache-agent is a Kubernetes DaemonSet that keeps a local, per-node
cache of container image tarballs in sync with the desired state declared by
`ImageCache` custom resources. The cache lets nodes restore critical images
into containerd (via the `containerd-image-preload` service shipped in this
repository) without depending on a registry or on Kubernetes being healthy.

The agent pulls cache images from an OCI registry and extracts their content
to a directory on the host. It never talks to containerd: importing the
tarballs is the preload service's job.

## ImageCache CRD

Cluster-scoped, no status subresource.

```yaml
apiVersion: image-cache.scality.com/v1alpha1
kind: ImageCache
metadata:
  name: worker-134-0-0
spec:
  # Exact key/value match against node labels, same semantics as a pod's
  # .spec.nodeSelector. Empty or absent selects every node.
  nodeSelector:
    kubernetes.io/os: linux
  # Required. The image whose layers contain the tarballs to cache.
  source: registry.example.com/boot-cache-worker:134.0.0
```

Validations:

- `source` is required and must read as a container image reference:
  `registry[:port]/repository[:tag][@sha256:<digest>]`, with a lowercase
  repository, at most 512 characters. The reference is not resolved at
  admission; only its shape is checked.
- `metadata.name` is capped at 63 characters: the name becomes a node label
  name (see below), and Kubernetes label names cannot exceed 63 characters.

Several ImageCache resources can select the same node: during an upgrade the
old and new versions coexist until the old resource is deleted.

Per-node sync status is intentionally not stored on the resource. A single
cluster-scoped object cannot represent divergent per-node states; node labels
can (Node Problem Detector pattern).

## Node labels contract

For every ImageCache selecting a node, the agent maintains a label on that
node:

```yaml
labels:
  image-cache.scality.com/worker-134-0-0: synced   # or: pending
```

- `pending`: the cache content for this resource is not (yet) on disk, or is
  on disk but not yet checked against `spec.source`.
- `synced`: the tarballs are fully extracted under the resource's cache
  directory, and their content is the one recorded at extraction.

If a resource stays `pending` longer than expected, look at the events the
agent records on it. Sync failures, failed checks of a seeded directory and
missing cache-path mounts are reported there. The label keeps its two values:

```console
kubectl describe imagecache worker-134-0-0
```

When an ImageCache is deleted or stops selecting the node, the agent removes
the label. Orchestration tooling can gate on the labels, e.g.:

```console
kubectl get nodes -l image-cache.scality.com/worker-134-0-0=synced
```

Absence of the label means either the node is not selected by this
ImageCache, or the agent has not completed a pass since the resource
appeared. Both look the same to a gate, and the startup and watch triggers
make the second case transient.

## Cache layout

Each ImageCache owns a subdirectory of the cache path, named after the
resource. An agent has one cache path, its `--cache-path` flag, which defaults
to `/var/lib/image-cache` like containerd-image-preload:

```
/var/lib/image-cache/
├── some-bootstrap-image.tar        # flat file: kept
├── worker-133-0-0/
│   ├── .image-cache-agent.json     # sentinel, written last
│   └── *.tar
└── worker-134-0-0/
    ├── .image-cache-agent.json
    └── *.tar
```

Per-resource subdirectories make name collisions between versions impossible
(two versions of the same cache image ship tarballs with the same file names)
and make garbage collection atomic: removing a resource's cache is removing
one directory.

The sentinel file is written after everything else. It marks the directory as
complete and records who wrote it:

- **Ownership**: the cache path belongs to image-cache. Garbage collection
  removes every entry no resource keeps, whoever wrote it: a directory with
  no sentinel or a damaged one, a link (not what it points to), an
  interrupted extraction. The agent logs what it removes. Only these stay:
  - regular flat files (a link goes): provisioning writes them, and the
    preload service restores from them;
  - a directory whose sentinel names another writer, `imagecachectl` for
    instance, until a resource adopts it (see the one-shot command below). A
    sentinel that names no owner counts as another writer;
  - `lost+found`, when the cache path is a filesystem of its own;
  - an extraction in progress: a hidden directory whose name contains
    `.tmp-` and that a writer still locks (see below);
  - a directory no resource claims whose sentinel cannot be read. It may be
    seeded, so it stays, and the pass fails until the sentinel can be read.

  Give `--cache-path` a directory of its own: anything else there is
  removed.
- **Completeness**: the sentinel lists the expected files with their digest
  and size, so a tarball deleted or replaced by hand is detected and the
  directory is extracted again (see "Content check" below). Whatever
  sits at a resource's path with no sentinel, a directory whose sentinel was
  deleted by hand for instance, is replaced by the agent, which owns the cache
  path. A link goes, not what it points to. The one-shot command never
  replaces it (see below).
- **Unreadable sentinel**: when a resource claims the directory and its
  sentinel cannot be read (an I/O error for instance), the agent pulls the
  image again and replaces the directory, so the node repairs itself. The old
  directory stays until the new one is extracted. When even `stat` fails on
  the sentinel, the agent touches nothing: the resource stays `pending` with a
  `SyncFailed` event, until `stat` works again or someone removes the
  directory. On a broken disk, `rm` can fail too: the filesystem has to be
  repaired first.
- **Traceability**: the sentinel records who wrote the directory, the source
  it was read from, the manifest digest, the diff IDs of the image's layers,
  and the digest of each file.

The name is the agent's own: an entry carrying it inside a cache image is
skipped, so the sentinel always describes what the store extracted. Entries
are extracted by base name, so nothing in an image can write outside its
directory. Directory entries are skipped, since everything lands flat, and any
other kind of entry refuses the image whole. A symbolic link or a device is
not written out, and skipping it would publish a resource short of an archive
while the sentinel calls it complete. `docker build` copies a symbolic link as
it finds it, dangling if it pointed outside the build context, which is how
that would happen. A hard link could be recreated from its target, but a boot
cache image has no use for one.

Extraction is atomic for a first extraction: layers are extracted to a
temporary directory next to the target, the sentinel is written, then the
directory is renamed into place. A re-extraction swaps remove-then-rename (a
rename cannot replace an existing directory), so a crash mid-swap can
transiently leave the resource absent; the next pass redoes the extraction.
A crash before the rename leaves a hidden `.<name>.tmp-*` directory next to
the target; garbage collection removes it on a later pass, the same as an
orphaned resource directory. The writer holds a `flock` on that directory
until it is done, and garbage collection skips a locked one: an import run by
hand on a node where the agent runs is not removed while it writes. The lock
goes with the process, so a crash does not leave it held. A directory cannot
be created already locked, so garbage collection can still remove it before
the writer locks it. The writer sees it gone and creates another one, up to
three directories in all.

A resource whose directory is complete and written by the agent is never
re-pulled: `spec.source` is effectively immutable once synced. A directory
`imagecachectl` seeded is checked once against `spec.source` before the agent
takes it over, see the one-shot command below. Publishing new content means
creating a new ImageCache (the name carries the version), not editing an
existing one.

## Content check

The store hashes each file (SHA-256) as it writes it, and records the digest
and the size in the sentinel. Every pass compares the files on disk with that
record: a file of another size is told at once, and one of the same size by
its digest. A mismatch makes the directory incomplete, and the resource is
extracted again like after a deletion.

Hashing a cache image at every pass would read up to a gigabyte on every
filesystem event. The agent remembers the digest of each file in memory, with
the device, inode, size, mtime and ctime it had, and hashes a file again only
when one of them changed. ctime is what makes this hold: `touch -r` restores
mtime, while nothing short of setting the clock restores ctime. An extraction
seeds that memory with the digests it computed, so the passes after it read
nothing. An agent that restarts hashes every file once.

Timestamps move by ticks, a second on some filesystems, so a file rewritten
in the tick it was hashed in would keep its key. A digest taken less than two
seconds after the file last changed is therefore not trusted, as Git does
with its racy entries, and the file is read again on the next pass. The
digests an extraction computed are trusted at once: they come from the bytes
written, and reading a gigabyte again right after a pull is what the memory
avoids. A same-size rewrite in that tick is seen only when the agent restarts.

So the check sees what goes through the filesystem. A change that touches no
metadata, bit rot or a write below the filesystem, is seen only when the
agent restarts.

The sentinel is the reference, so a file changed together with the digests
of its sentinel is not seen. Writing there takes root on the node or the
agent's uid, which can also replace the images in containerd or the agent
itself. The check repairs mistakes and accidents. It is not a defence
against an attacker on the node.

A JSON file of digests was rejected: it would be one more entry in the cache
path for garbage collection, the watcher and the one-shot command to know
about, to save one read per restart.

A label in the cache image listing each file with its digest and size was
rejected for now, as the gain is small. The layers are already checked
against the manifest while they are pulled, and the digests are taken from
the same stream as the files are written. Comparing a seeded directory with
an image without pulling it is done by the diff IDs (see "Adopting a seeded
directory"). What the label would add: catch a badly packaged build, and,
with an image of several layers, tell which files a layer brings. It is worth
a look again if the boot cache images get more than one layer.

`imagecachectl` checks names only. It runs on every convergence, reading a
gigabyte each time to find nothing to do would be its whole cost, and
repairing is the agent's job.

A sentinel written before the store hashed its files lists only names, and
only the names are checked, for as long as its resource exists. An upgrade
that replaces the ImageCache resources has garbage collection remove those
directories with the old resources. An agent upgraded alone keeps them.

## Reconciliation model

The agent reconciles the node as a whole rather than one ImageCache at a
time. Every trigger enqueues the same single key, and each pass rebuilds the
full desired state and converges the disk and the node labels to it. That key
is the node's name: nothing reads it back, but it is what the manager logs as
the object being reconciled, which is what a log aggregator groups on.

Triggers:

- Any ImageCache event (create, update, delete), mapped to the single key.
- Filesystem events (fsnotify) on the cache path, so a manual deletion of
  tarballs is repaired quickly. The cache path is watched together with the
  resource directories under it: fsnotify is not recursive, and a watch on
  the cache path alone would report a whole resource directory disappearing
  but not a single tarball deleted inside one. Watchers are set again after
  each pass, since resource directories come and go and a sync replaces one
  at the same path. Temporary directories are
  not watched, so an extraction, by the agent or by another process, raises
  no event until its rename. A write in a resource directory triggers, since
  a pass checks the content of the files. A write at the root goes to a flat
  file, which no pass checks, and is ignored: a copy of a large archive would
  otherwise trigger pass after pass. A burst of writes collapses into one
  pass in the workqueue.
- A periodic resync as a safety net, every hour by default
  (`--resync-period`). It is not what retries a failed pass, which is
  requeued with backoff, nor what repairs tampering, which raises a
  filesystem event. It only bounds how long a drift that raised no event at
  all can last, such as one spanning an agent restart.
- A startup trigger guarantees one pass when the agent boots, so stale
  labels and directories from a previous life are cleaned up even if no
  ImageCache exists anymore.

One pass:

1. Compute `desired`: the ImageCache resources whose `nodeSelector` matches
   the labels of the node named by `NODE_NAME` (downward API).
2. For each desired resource: if its directory is complete and the agent
   wrote it, done. If another writer wrote it (`imagecachectl` for
   instance), set the label to `pending` and check that it holds the
   resource's image before adopting it (see the one-shot command below).
   Otherwise set the label to `pending`, pull `spec.source` (linux/amd64),
   extract atomically, then set the label to `synced`.
3. Garbage-collect: in the cache path, delete what no desired resource
   claims, within the ownership rules above.
4. Remove `image-cache.scality.com/*` node labels that no desired resource
   claims.

Failures are handled per resource inside the pass: a resource whose image
cannot be pulled keeps its `pending` label and gets a Kubernetes event
recorded against it, while the other resources still converge. Errors are
aggregated and the pass is requeued with backoff. Each one is stamped with a
sentinel from `scality/go-errors` where it enters the agent, so an API
problem, a registry problem and a filesystem problem stay distinguishable
with `errors.Is` once they have been aggregated.

This level-triggered model needs no finalizers. Deletion is not a special
case: the resource simply disappears from the desired state, so a deletion
is repaired by the next full pass, the startup one included when the agent
was down.

Finalizers were considered and rejected: with per-resource reconciliation,
cleanup after deletion would require one finalizer per node on a shared
cluster-scoped resource, which is fragile: a decommissioned node would
leave a finalizer behind and block the deletion forever.

## Image pulling

Pulling and extraction use
[go-containerregistry](https://github.com/google/go-containerregistry):

- Pulling an image and walking its layers is its core use case. The layers
  are read one after the other and their entries passed on as they are, not
  through `mutate.Extract`: that one flattens the image, and on the way it
  drops every relative link whose target leaves the image root, which is the
  one link the store most needs to refuse. A boot cache image is built from
  scratch and only adds files, so the flattening buys nothing, and a layer
  that deletes a file of an earlier one is refused instead.
- Multi-arch indexes are resolved client-side (`remote.WithPlatform`), which
  is exactly what a static, spec-compliant registry expects from its clients.
- Its in-memory registry (`pkg/registry`) lets tests exercise the real pull
  path without infrastructure.
- TLS goes through its default transport, which trusts the system CAs.
  `--ca-file` adds a PEM bundle to that pool instead of replacing it, so a
  registry behind a public certificate stays reachable next to one signed by
  a private CA. An unusable bundle stops the agent at startup rather than
  failing every pull. The bundle is read again at each request, and a new
  content builds a new transport, so a renewed CA is trusted without a
  restart. The agent only reaches the registry to pull, so a watcher would
  bring nothing more. A bundle that turns unusable keeps the last usable CAs.
  `--insecure-skip-tls-verify` turns verification off for test clusters. It
  excludes `--ca-file`, so neither setting wins in silence.
- On its own, the library also tries plain HTTP for a loopback or private IP
  address, or a `localhost` host name, and nothing turns that off. The agent
  hands it a transport that refuses any plain HTTP request to a registry that
  is not listed, before the request leaves, so only the HTTPS attempt is left
  to answer and a bad certificate fails the pull again. It only checks the
  registry of the pulled image: a redirect to another host, such as blob
  storage on plain HTTP, goes through, each blob being checked against its
  digest. Without it, a registry on a private address, the usual case on
  premises, would be reached over plain HTTP whatever the list says.
  `imagecachectl import` goes through the same transport: without
  `--plain-http` it refuses plain HTTP to such an address too.
  `--plain-http-registry` lists registries, as `host[:port]`, to mark
  insecure (`name.Insecure`). For those, the client tries HTTPS first, and
  also HTTP when HTTPS fails or takes more than 300ms: the first answer wins,
  on every pull. So marking a registry also weakens it if it serves HTTPS: a
  certificate error no longer fails the pull, and anyone on the path can
  answer the HTTP attempt (port 80 when the reference names no port). That
  is why the setting is a list and not a switch: a single global flag would
  weaken every HTTPS registry the resources name to serve one plain HTTP
  registry. Docker's `insecure-registries` and containerd's `hosts.toml`
  scope it the same way.
  An entry matches the registry of a parsed reference
  (`Context().RegistryStr()`) exactly, see
  [Configuration](README.md#configuration) for how to write one. The list
  goes with `--ca-file`, which covers the registries that serve TLS, and
  excludes `--insecure-skip-tls-verify`, meant for test clusters only.
  `imagecachectl import` keeps a `--plain-http` switch: it pulls one source
  per run, so the switch already covers that source's registry alone, or
  the mirror when `--mirror` is given.
- The library has no mirror support. `--mirror <host[:port]>` adds one global
  mirror, tried before the registry each source names, as containerd does with
  `hosts.toml`. The source keeps its real name (`ghcr.io/scality/...`), and
  the puller builds `<mirror>/<repository>:<tag>` (or `@<digest>`) from the
  mirror's registry name, never by parsing a string: a short host name would
  read as a Docker Hub repository. Each registry API request to the mirror,
  under `/v2/`, carries `ns=<registry>`, the query parameter containerd sends;
  a registry that honours it prepends it to the repository. Docker Hub goes as
  `ns=docker.io`. The mirror is a registry like any other: `--ca-file` covers
  it, and it is reached over plain HTTP only if `--plain-http-registry` lists
  it. Rewriting the reference rather than the host of each request lets the
  library pick the scheme and name the mirror in its errors.
  The choice is made before any layer streams. A pull uses the mirror once it
  has resolved the manifest and the configuration and answered a HEAD for
  every layer: without the HEAD, a mirror missing one layer would fail the
  pull on every pass and the registry would never be tried. A resolve (the
  adoption check) reads no layer, so it asks no HEAD. Otherwise the registry
  is tried, and when both fail the error carries both causes. When the
  registry answers, the mirror's failure is logged rather than returned, since
  nothing failed: the agent logs it, and `imagecachectl` prints it as a
  warning. The layers then stream from whichever answered: a mirror lost
  during the stream fails the pull, and the next pass resolves again.
  The mirror is trusted the way containerd trusts one. It is expected to hold
  the images: a pull-through proxy that fetches a blob only on a GET would
  answer the HEAD with a 404 and be passed over. For a source by tag, the
  mirror's tag wins, even if the registry has moved it since; a source by
  digest does not have that gap. The sentinel records the source as the
  resource gives it, never the mirror reference. A source that already names
  the mirror is pulled once, with no `ns`. One mirror per registry is out of
  scope.
  `imagecachectl import --mirror` does the same. Its `--plain-http` then goes
  to the mirror, not to the source's registry, so it goes with `--ca-file`,
  which covers that registry. The command runs on a host that may resolve no
  cluster name, so the mirror is given in a form the host can reach, such as
  an IP.

The cache images are regular container images (they must remain importable
and mountable with `ctr` by provisioning tooling), so an artifact-oriented
client such as oras-go would bring no benefit here. The puller sits behind a
small interface in its own package, so the implementation can change without
touching the reconciler.

## The one-shot command

A node being installed has no Kubernetes to run the agent in, and its kubelet
needs images before it starts. `imagecachectl` does one resource's worth of
that work from a command, and ships in its own RPM.

It is the same two pieces behind a different entry point: the puller above,
with a second implementation reading a docker archive on disk (the form the
installation media carries, where there is no registry to reach), and the same
store, so the layout and the sentinel are the agent's, not a second format.

Three consequences worth stating:

- **The name is the caller's.** It becomes the resource directory, and the
  agent recognises a resource by it. Given the name the `ImageCache` will
  carry, the agent finds the directory complete and adopts it once it has
  checked the content (below). Given any other name, the directory stays:
  garbage collection leaves what the command wrote, and no resource claims
  it, so it is the caller's to remove. The command validates the name as a
  DNS-1123 subdomain, the rule the API server applies to the resource, so the
  two cannot disagree on what a name is.
- **It replaces only what the store wrote.** The swap that publishes a
  resource removes whatever is at the destination first, so the command
  refuses any directory that does not bear the sentinel (the agent's one
  exception is under Completeness). A name is not a claim on what
  happens to sit under it: without the check, a resource named after a
  neighbour of the cache path is an `rm -rf` of somebody else's data, run as
  root.
- **It fills once.** The state of the directory decides, not a comparison
  against the registry: once a resource is complete the command reaches no
  registry, whatever the source now points at. Keeping a node up to date is
  the agent's job, and a command that ran again on every convergence would be
  a second, weaker one.

### Adopting a seeded directory

The sentinel names its writer, so the agent tells what the command seeded from
what it wrote itself. Garbage collection leaves the command's directories
alone: at install the agent can land before the resources that name them, and
collecting a seeded cache would pull the same gigabyte again.

A resource that claims a seeded directory keeps its node `pending` until the
agent has checked the content. The agent resolves `spec.source`, which reads
the manifest and the configuration and never a layer. It compares the diff
IDs of the layers, in order, with the ones the command recorded:

- the same image: the agent rewrites the owner in the sentinel, through a
  temporary file renamed over it, and labels the node `synced` without
  pulling. From then on the directory is the agent's, to refresh and to
  collect.
- another image: the directory is replaced like any other that does not hold
  what its resource asks for.
- the source cannot be resolved: the directory is left as it is, and the next
  pass tries again.

The diff IDs identify the content because the cache holds nothing else: the
files come from the layers. They are the digests of the uncompressed layers,
so they do not depend on how the image is stored. The other identities do:

- the source string: the first node is seeded from an archive path and its
  resource names a registry reference. The string also changes with the
  registry endpoint.
- the manifest digest: it changes when an image is saved or pushed.
- the configuration digest: a format conversion, Docker to OCI for example,
  writes the configuration out again in another key order. The content is
  the same, the digest is not.

## Container image and deployment

The agent ships as a distroless, rootless, amd64-only image:
`gcr.io/distroless/static:nonroot` base, static binary, numeric
`USER 65532:65532` (a named user with `runAsNonRoot` fails container
creation).

It deploys as a DaemonSet (sample under `config/`): `NODE_NAME` from the
downward API, control-plane tolerations, read-only root filesystem.

Three deployment constraints follow from the cache path living on the host:

- **The mount must cover the cache path.** The pod mounts the host path at
  the identical container path (the sample mounts the default
  `/var/lib/image-cache`). A cache path the mount does not cover would
  silently write to the container filesystem; the agent therefore refuses to
  process a resource while the cache path does not exist, records an event,
  and leaves the label `pending`. Changing `--cache-path` means changing the
  mount with it, and the old directory is no longer collected: remove it by
  hand.
- **The agent writes past file permissions, with `DAC_OVERRIDE`.** The
  cache path is root's, and so is what `imagecachectl` seeds. `fsGroup` does
  not apply to hostPath volumes, and a chown at pod start would miss what is
  seeded later. The binary carries `cap_dac_override` as a file capability,
  and the pod keeps `DAC_OVERRIDE` in its bounding set. Adding it to the pod
  alone does nothing: a non-root process starts with an empty effective set.
  Without it in the pod, the binary fails to start with `operation not
  permitted`. `DAC_READ_SEARCH` is not enough: the agent also writes and
  removes.
- **The namespace must enforce the `privileged` Pod Security Standard.**
  hostPath volumes are already disallowed at the `baseline` level, so the
  agent's namespace needs
  `pod-security.kubernetes.io/enforce: privileged` (see `test/e2e` for a
  working example).

## RBAC

- `imagecaches`: get, list, watch
- `nodes`: get, list, watch, patch (labels)
- `events` (`events.k8s.io`): create, patch

The agent never writes ImageCache resources (no status, no finalizers).

## Testing

- Unit tests: cache store (atomic extraction, sentinel handling, content
  check and its memory, garbage collection ownership rules), node-selector
  matching, label diffing.
- Puller tests against go-containerregistry's in-memory registry, pulling a
  forged image whose layers contain tarballs.
- envtest: the full reconciler with a fake puller, from resource lifecycle to
  node labels and on-disk state: failure paths, adoption of a seeded
  directory, and entries the agent did not write.
- A kind-based e2e suite on a control plane and a worker: CRD installed,
  agent running on both nodes, garbage collection of root-owned directories,
  which needs `DAC_OVERRIDE`, and node labels cleared on deletion. A source
  nobody listens on leaves the node `pending`. Two registries run in the
  cluster: a pull over plain HTTP lands on the selected node only, and a
  registry signed by a private CA is refused until the shipped CA patch is
  applied. With `--mirror`, a source the registry does not hold is pulled
  from the mirror, then from the registry once the mirror is stopped. An
  archive rewritten on the node with other content of the same size is
  extracted again. `imagecachectl` seeds two directories on the
  worker: the agent adopts the one holding the image its resource names, with
  no extraction, and replaces the other.
