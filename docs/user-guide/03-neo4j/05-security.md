# Security

Credentials, transport encryption, and how the pods are hardened. The one part that surprises people
is the label the operator requires on Secrets, so that is explained rather than just stated.

## Authentication

The simplest option is to let the operator generate the initial password:

```yaml
spec:
  auth:
    generatePassword: true
```

It creates `<name>-auth`, a Secret with a single `NEO4J_AUTH` key holding `neo4j/<password>`, labels
it so it can be mounted, and records the name in status. The password is never written to the
resource, to logs or to events:

```bash
kubectl get neo4j dev -n default -o jsonpath='{.status.credentials.secretName}{"\n"}'
kubectl get secret dev-auth -n default -o jsonpath='{.data.NEO4J_AUTH}' | base64 -d && echo
```

This is a bootstrap credential: `NEO4J_AUTH` is read once, when the database is first initialised.
Editing `<name>-auth` by hand afterwards does **not** change the password inside a running database —
the value is already baked in, and the operator would then be holding a Secret that disagrees with the
live password. To change the password of a running instance, file a
[`Neo4jPasswordRotation`](#rotating-the-admin-password): the operator runs the `ALTER USER` for you and
updates the Secret in the same step, so the two never drift.

### Bring your own password

Provide the Secret yourself when the password comes from a vault, or must be identical across
environments:

```yaml
spec:
  auth:
    passwordSecretRef:
      name: neo4j-credentials
```

The Secret needs the `NEO4J_AUTH` key in `user/password` form, and two labels:

```bash
kubectl create secret generic neo4j-credentials -n default \
  --from-literal=NEO4J_AUTH='neo4j/a-strong-password'

kubectl label secret neo4j-credentials -n default \
  neo4j.com/mountable-by-operator=true \
  neo4j.com/allowed-for=dev
```

The Neo4j image sets the initial password through a command line, so a few values cannot work:
the password must not start with `-` nor contain `/`, the user part must be `neo4j`, and the
password cannot be `neo4j`. The operator checks this before creating anything and reports
`AuthSecretInvalid` rather than letting the pod crash-loop — see
[Errors](../05-reference/errors.md#authsecretinvalid). Generated passwords are alphanumeric and
never hit these rules.

`generatePassword: true` and `passwordSecretRef` are mutually exclusive, and admission says so.
Example: [`examples/standalone/02-auth-existing-secret.yaml`](../../../examples/standalone/02-auth-existing-secret.yaml),
with more detail in [`examples/secrets/README.md`](../../../examples/secrets/README.md).

`spec.auth.ldap` exists in the schema and does nothing yet.

### Rotating the admin password

`NEO4J_AUTH` only sets the password at first boot (see above), so rotation is two changes that must
land together: the password inside the running database, and the `NEO4J_AUTH` the operator
authenticates with. Overwriting `<name>-auth` in place does neither safely — it destroys the only
credential the operator could use to reach the database and run the change (a chicken-and-egg: to
`ALTER` the password you must first authenticate with the current one).

A `Neo4jPasswordRotation` closes that gap. An external owner — a human, or a secret manager such as
Vault / External Secrets — stages the **new** password in its own Secret and leaves the live
`<name>-auth` (the **old** value) untouched. The operator authenticates with the still-live old value,
runs `ALTER USER neo4j SET PASSWORD` over the `system` database, then writes the new value into
`<name>-auth`. The old password therefore survives until the `ALTER` lands — there is no window where
the operator cannot reach the database.

```yaml
# The staged Secret: the NEW credential, delegated to the operator for this instance.
apiVersion: v1
kind: Secret
metadata:
  name: dev-new-credential
  labels:
    neo4j.com/mountable-by-operator: "true"
    neo4j.com/allowed-for: dev            # must equal the Neo4j metadata.name
stringData:
  NEO4J_AUTH: "neo4j/a-new-strong-password"
---
apiVersion: neo4j.com/v1
kind: Neo4jPasswordRotation
metadata:
  name: rotate-dev
spec:
  neo4jRef:
    name: dev
  newPasswordSecretRef:
    name: dev-new-credential
  deleteNewSecretOnSuccess: false         # default; see below
```

```bash
kubectl apply -f rotate-dev.yaml
kubectl get neo4jpasswordrotation rotate-dev -n default -w   # short name: n4jpr
# NAME         CLUSTER   PHASE       REASON
# rotate-dev   dev       Succeeded   RotationSucceeded
```

On `Succeeded`, `<name>-auth` holds the new password and the database accepts it; the old password no
longer works. The record is a **one-shot, immutable run log** (like `Neo4jRestore`): its spec cannot be
edited, and re-applying it does nothing. To rotate again, file a new `Neo4jPasswordRotation`.

What to know before you use it:

- **The target must be `Ready`.** The operator waits (`RotationBeforeReady`) rather than dialing a
  database that is not serving yet.
- **Admin Bolt needs TLS or the opt-in.** Rotation opens an admin session, so the instance needs
  either `trust.certificates.bolt` (verified TLS) or `trust.insecureAdminConnection: true` — the same
  NEO-004 rule as [the operator's own admin session](#the-operators-own-admin-session). This applies in
  **Standalone** as well as Cluster.
- **The staged Secret is delegated, like a BYO password.** It needs both labels above, carries
  `NEO4J_AUTH` in `neo4j/<password>` form, and its user must be `neo4j` (rotation changes the password,
  not the user). An undelegated Secret is refused with `RotationAuthUndelegated`.
- **The staged Secret is the only copy of the new password until write-back lands**, so the operator
  never deletes it on a failure. Set `deleteNewSecretOnSuccess: true` to have it cleaned up once the
  rotation reports `Succeeded`; the default (`false`) leaves it to its owner.
- **No pod restart.** The auth Secret is in no StatefulSet checksum, so rotation does not roll the
  workload.
- **Roll-forward, never rollback.** If the `ALTER` succeeds but writing `<name>-auth` back fails, the
  database holds the new password while the Secret still holds the old. The operator retries: it finds
  the old credential no longer authenticates, confirms the new one does, and finishes the write-back —
  converging without ever reverting the database. A failed `ALTER` is terminal (`RotationAlterFailed`)
  and leaves both the database and the Secret on the old password.

Reasons the record can carry are in [Errors](../05-reference/errors.md). Example:
[`examples/password-rotation/01-rotate.yaml`](../../../examples/password-rotation/01-rotate.yaml).

## Why the operator requires opt-in labels

Every Secret the operator mounts must carry `neo4j.com/mountable-by-operator: "true"` — secret
mounts, TLS material, plugin licences, and bring-your-own passwords. Auth Secrets additionally need
`neo4j.com/allowed-for: <resource name>`. If you came from the Helm chart, which asked for nothing of
the sort, that looks like gratuitous friction. It is not, and the reason is worth two minutes.

**With Helm, you create the pod.** The chart renders a pod spec that mounts a Secret, and the API
server checks whether *you* may create that pod. In Kubernetes, being able to create a pod in a
namespace is already equivalent to being able to read every Secret in it — you control the pod spec,
so you can mount anything and read it. Naming a Secret in Helm values granted you nothing you did not
already have. No third party acted on your behalf, so no consent mechanism was needed.

**With an operator, someone else creates the pod.** You write a `Neo4j` resource, and the operator —
a separate identity, with its own permissions — mounts and reads the Secrets you named. That turns a
narrow permission into a broad one: *being allowed to write a `Neo4j` resource becomes, in effect,
being allowed to read any Secret in the namespace.* Someone deliberately denied pod creation gets
back exactly the capability that denial was meant to withhold.

The labels close that gap. They move the decision from whoever writes the resource to whoever owns
the Secret, and they shrink what a `Neo4j` author can reach from "every Secret in the namespace" to
"the Secrets someone explicitly offered".

So the labels do not make the operator safer than Helm. They restore a property Helm got for free.
If you want the historical parallel: Helm 2's Tiller had the same problem, and the fix was to delete
the server-side component entirely. An operator cannot do that — being the server-side component is
the point — so it rebuilds the property with consent instead. Note also that Helm driven by Argo CD
or Flux reintroduces a privileged controller with no equivalent control, so against Helm plus GitOps
these labels are a net gain rather than a restoration.

### When the label actually buys you something

Be honest about the conditions, because they determine whether this is a real boundary or a
formality:

| Your situation | What the label is worth |
|----------------|------------------------|
| The people writing `Neo4j` resources can also patch Secrets in that namespace | Nothing. They can label any Secret themselves. It is ceremony. |
| They hold only `Neo4j` write permission, and a platform team owns the Secrets | A genuine capability boundary — the mechanism that makes least-privilege delegation expressible at all |

The generated-password path is labelled automatically, so the default experience asks nothing of you.

### The second label

`neo4j.com/allowed-for` is required on bring-your-own auth Secrets specifically, because an auth
Secret is not only mounted into a pod: the operator **reads it** to open an administrative Bolt
session — cluster formation needs one. That is a borrowed credential rather than a mounted file, so
the grant is narrowed from "any `Neo4j` resource in this namespace" to one named resource.

It closes a chain where you reference another instance's auth Secret and steer the operator's
administrative session at that instance. The second half of that chain is already blocked
independently, since the operator always dials the short in-cluster Service name and ignores
`connectivity.clusterDomain` when doing so, which makes this label defence in depth rather than the
only guard. Within a single namespace Kubernetes gives you no tenancy boundary anyway — co-tenants can
read each other's Secrets and exec into each other's pods directly.

### What the labels do not protect

They are not confidentiality against the operator. Kubernetes RBAC cannot filter by label, so the
operator's permissions cover every Secret in the namespaces it watches, and it reads a Secret before
it evaluates the label. At the moment it refuses one, it has already seen the contents.

The property is therefore: the operator will not **propagate** an unlabelled Secret into a pod you
control, and will not **use** it as a credential. It is not: the operator **cannot** read it. If the
operator is compromised or its token leaks, every Secret in the watched namespaces is exposed
regardless of labels. Keep the watch scope narrow — see
[Watch scope and RBAC](../02-operator-installation/04-operator-scope.md).

### What you see when a label is missing

The check needs to read the Secret, so it cannot be a schema rule; it runs during reconcile, and
optionally at admission when the validating webhook is enabled, which it is not by default. With the
webhook off, the resource is accepted and then refused — nothing is deployed, and the refusal is
reported twice:

```bash
kubectl get neo4j dev -n default \
  -o jsonpath='{range .status.conditions[?(@.type=="Error")]}{.reason}: {.message}{"\n"}{end}'

kubectl describe neo4j dev -n default | tail -20
```

The reason is `SecretNotMountable` when the mountable label is missing, `SecretNotDelegated` when the
delegation label is missing or names another resource, and the same identifier appears on a Warning
Event. Both are catalogued in the [error reference](../05-reference/errors.md). No StatefulSet is
created in either case, which is the actual security property.

## Transport security

Neo4j traffic is unencrypted unless you configure TLS. You supply the material; there is no
self-signed fallback, deliberately, because a certificate nobody validates is worse than none.

```yaml
spec:
  trust:
    enabled: true
    certificates:
      bolt:
        privateKey:
          secretName: neo4j-bolt-tls
          subPath: tls.key
        publicCertificate:
          secretName: neo4j-bolt-tls
          subPath: tls.crt
      https:
        privateKey:
          secretName: neo4j-https-tls
          subPath: tls.key
        publicCertificate:
          secretName: neo4j-https-tls
          subPath: tls.crt
```

Those Secrets need the mountable label, like every Secret the operator mounts.

Three policies exist, one per traffic type: `bolt` for driver connections, `https` for the HTTP
listener, and `cluster` for member-to-member traffic. Which ones you must set depends on the
topology, and admission enforces it:

| Topology | With `trust.enabled: true` |
|----------|---------------------------|
| Standalone | At least one of `bolt` or `https`; `cluster` is rejected |
| Cluster | `cluster` is **required**; `bolt` and `https` as needed |

Encrypting client traffic while leaving replication in the clear would be a false sense of security,
which is why a cluster cannot opt out of the `cluster` policy.

Serving HTTPS also needs the listener enabled — see [Connectivity](04-connectivity.md#listeners).

### The operator's own admin session

In Cluster mode the operator drives membership over an authenticated Bolt session as `neo4j`, so it
needs to know how it may open one. Give Bolt certificates as above, or state explicitly that the
session may run unencrypted:

```yaml
spec:
  trust:
    insecureAdminConnection: true
```

A Cluster declaring neither is rejected at admission, since the operator could form nothing. The flag
opens no port and weakens no protocol — without `bolt` TLS the connector is already in the clear for
every client — it only records that you accept the operator's password travelling that way, and it
raises a Warning event each time the session is opened. In Standalone mode the operator forms nothing,
so it opens an admin session only for on-demand operations — [restoring a database](10-backup-restore.md)
and [rotating the admin password](#rotating-the-admin-password). A Standalone that runs one of those
needs the same TLS-or-opt-in (otherwise the operation stops with the admin-Bolt TLS requirement); a
Standalone that never does needs neither. See
[Clustering](02-clustering.md#the-operator-needs-an-admin-session).

### Client certificates

Require or accept client certificates, and supply the CA bundle used to validate them:

```yaml
spec:
  trust:
    enabled: true
    certificates:
      bolt:
        clientAuth: Require
        trustedCerts:
          sources:
            - secret:
                name: client-ca
                items:
                  - key: ca.crt
                    path: ca.crt
```

`clientAuth` is `None`, `Optional` or `Require`. Both `Optional` and `Require` need a non-empty
`trustedCerts.sources`: `Optional` still validates any certificate a client presents, so without a CA
bundle every presented certificate is rejected. Trusted certificate sources are projected volume
sources, so they must name their items explicitly, and Secrets among them need the mountable label.
Sources that would expose ambient cluster identity — service account tokens, the downward API,
cluster trust bundles — are rejected.

### Certificate renewal

```yaml
spec:
  trust:
    reload:
      enabled: true
```

This turns on reload without a restart: a reissued or renewed **leaf** certificate is applied to the
running pods in place, so scaling the cluster (which reissues the shared cert as the per-member SANs
change) and cert-manager renewals no longer roll the primaries.

How it works, and what to plan around:

- **Leaf cert/key are picked up without a restart.** They are mounted as whole-Secret directories
  that Kubernetes refreshes in place, and the operator then runs Neo4j's `dbms.security.reloadTLS()`
  on each member and confirms each one serves the new certificate before it considers the rotation
  done. You need an admin Bolt path for this — `trust.certificates.bolt` (recommended) or
  `trust.insecureAdminConnection`.
- **Trusted CA bundles still roll the pods.** `trustedCerts.sources` stay `subPath`-mounted, so
  changing a CA bundle hashes onto the StatefulSet (`neo4j.com/tls-checksum`) and starts a rolling
  restart. CA changes are rare; leaf rotation is the frequent case and is the one made restart-free.
- **With `reload.enabled` off**, any TLS material change (leaf or CA) rolls the pods, as before.
  `kubectl rollout restart` always works — the operator keeps `kubectl.kubernetes.io/restartedAt`
  instead of overwriting it on the next reconcile.

Upgrading to the operator version that ships this change re-renders the StatefulSet once (the leaf
mount layout changes), so expect a single rolling restart the first time.

### Certificates issued by cert-manager

Instead of supplying key and certificate Secrets yourself, let the operator provision them. Set
`certManager.enabled` and give each policy a target `secretName` only — no `privateKey` or
`publicCertificate`:

```yaml
spec:
  trust:
    enabled: true
    reload:
      enabled: true
    certManager:
      enabled: true
      issuerRef:
        name: corp-ca
        kind: ClusterIssuer     # or Issuer
      includeIngressHosts: true # merge ingress hosts into bolt/https SANs
      dnsNames:
        - bolt.prod.example.com # extra SANs, e.g. an external load balancer
    certificates:
      bolt:
        secretName: prod-bolt-tls
      cluster:
        secretName: prod-cluster-tls
```

The operator creates one `cert-manager.io/v1` `Certificate` per configured policy, named
`{cr-name}-{policy}-tls` and owned by the Neo4j resource, so it is garbage collected with the CR.
cert-manager writes `tls.crt` and `tls.key` into your `secretName`, and the operator mounts them at
the paths Neo4j expects. This needs cert-manager installed in the cluster: if the `Certificate` CRD
is absent the reconcile fails rather than silently doing nothing.

The certificate SANs are derived, not guessed. Every policy gets the in-cluster DNS names Neo4j
actually advertises — the client Service for Bolt and HTTPS, the per-member internals Services for
cluster traffic — enumerated per member rather than covered by a namespace wildcard. `dnsNames` and
ingress hosts are added to the bolt and https certificates only; the cluster certificate stays on
member discovery names. Scaling the deployment updates the `Certificate` and cert-manager reissues.

While issuance is in flight, `TLSReady` reports `CertificatePending` and the operator requeues.

A cert-manager policy and a bring-your-own policy are mutually exclusive: setting `secretName`
alongside `privateKey` or `publicCertificate` is rejected.

Examples: [`examples/standalone/07-tls-https-bolt.yaml`](../../../examples/standalone/07-tls-https-bolt.yaml),
[`examples/cluster/08-tls-cert-manager.yaml`](../../../examples/cluster/08-tls-cert-manager.yaml),
[`examples/cluster/06-tls-full.yaml`](../../../examples/cluster/06-tls-full.yaml),
[`examples/cluster/07-tls-cluster-only.yaml`](../../../examples/cluster/07-tls-cluster-only.yaml).

## Pod and container hardening

On Kubernetes the Neo4j container runs as uid and gid 7474 with a matching fsGroup, so a freshly
provisioned volume is writable without root. On OpenShift — self-managed, ROSA, or Azure Red Hat
OpenShift — the operator leaves `runAsUser`, `runAsGroup`, and `fsGroup` unset. `restricted-v2`
assigns a UID from the project range and rejects a fixed `7474`. That choice is the operator's
`platform` value (`auto` by default, which detects `security.openshift.io`), not a field on the
`Neo4j` resource. See the [chart README](../../../charts/neo4j-operator/README.md#openshift).

Override the contexts when your cluster's policies demand something specific:

```yaml
spec:
  security:
    podSecurityContext:
      runAsNonRoot: true
      fsGroup: 7474
      seccompProfile:
        type: RuntimeDefault
    containerSecurityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: false
      capabilities:
        drop: [ALL]
```

These are the standard Kubernetes types, passed through as given. `readOnlyRootFilesystem: true` is
not something Neo4j tolerates without extra mounts, so treat it as an experiment rather than a
default.

### ServiceAccount

```yaml
spec:
  security:
    serviceAccount:
      create: true
      annotations:
        example.com/team: platform
```

The workload gets its own ServiceAccount, named after the resource. Cloud workload-identity
annotations — the ones that bind a pod to an IAM role on EKS, GKE or AKS — are rejected: they would
let a `Neo4j` author mint cloud credentials for the database pod, which is a much larger grant than
"run a database".

### NetworkPolicy

```yaml
spec:
  security:
    networkPolicy:
      enabled: true
      # Required when enabled (NEO-010) — client ports never use an empty From.
      ingressFrom:
        - podSelector: {}   # any pod in this namespace; tighten with matchLabels
      # Optional narrower peers (otherwise ingressFrom is reused):
      # backupFrom: [...]
      # metricsFrom: [...]
```

Off by default. When enabled, `ingressFrom` is required so Bolt/HTTP/HTTPS are not
reachable from every pod in the cluster. Cluster-internal ports stay same-namespace only.
Egress is not managed here — rely on your CNI / platform policies. A policy is inert without
a NetworkPolicy-enforcing CNI.

Example: [`examples/standalone/22-security.yaml`](../../../examples/standalone/22-security.yaml).

## Next

[Connectivity](04-connectivity.md) · [Operations](09-operations.md) ·
[Error reference](../05-reference/errors.md)
