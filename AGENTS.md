# meridio-2 - AI Agent Guide

## Project Structure

**Single-group layout (this project):**
```
cmd/<binary>/main.go           Entry points: controller-manager, stateless-load-balancer,
                               router, network-sidecar
pkg/app/app.go                 controller-manager setup (registers controllers/webhooks)
api/v1alpha1/*_types.go        CRD schemas (+kubebuilder markers)
api/v1alpha1/zz_generated.*    Auto-generated (DO NOT EDIT)
internal/controller/<name>/*   Reconciliation logic, one package per controller
internal/webhook/v1alpha1/*    Validation/defaulting (L34Route)
internal/*                     Other packages, e.g. data plane (bird, nfqlb, nftables)
config/crd/bases/*             Generated CRDs (DO NOT EDIT)
config/rbac/manager-role.yaml   Hand-maintained namespace-scoped Role
config/rbac/manager-clusterrole.yaml  Hand-maintained ClusterRole (GatewayClass only)
config/rbac/lb-serviceaccount.yaml    Hand-maintained ServiceAccount and Role for LB Pods
config/templates/*             LB Deployment template used by the Gateway controller
config/samples/*               Example CRs (edit these)
Makefile                       Build/test/deploy commands
PROJECT                        Kubebuilder metadata Auto-generated (DO NOT EDIT)
```

**Multi-group layout** (for projects with multiple API groups):
```
api/<group>/<version>/*_types.go       CRD schemas by group
internal/controller/<group>/*          Controllers by group
internal/webhook/<group>/<version>/*   Webhooks by group and version (if present)
```

Multi-group layout organizes APIs by group name (e.g., `batch`, `apps`). Check the `PROJECT` file for `multigroup: true`.

**To convert to multi-group layout:**
1. Run: `kubebuilder edit --multigroup=true`
2. Move APIs: `mkdir -p api/<group> && mv api/<version> api/<group>/`
3. Move controllers: `mkdir -p internal/controller/<group> && mv internal/controller/*.go internal/controller/<group>/`
4. Move webhooks (if present): `mkdir -p internal/webhook/<group> && mv internal/webhook/<version> internal/webhook/<group>/`
5. Update import paths in all files
6. Fix `path` in `PROJECT` file for each resource
7. Update test suite CRD paths (add one more `..` to relative paths)

## Critical Rules

### Never Edit These (Auto-Generated)
- `config/crd/bases/*.yaml` - from `make manifests`
- `config/webhook/manifests.yaml` - from `make manifests`
- `**/zz_generated.*.go` - from `make generate`
- `PROJECT` - from `kubebuilder [OPTIONS]`

### Hand-Maintained RBAC
- `config/rbac/manager-role.yaml` - namespace-scoped Role (edit manually)
- `config/rbac/manager-clusterrole.yaml` - ClusterRole for cluster-scoped resources (edit manually)
- `config/rbac/lb-serviceaccount.yaml` - ServiceAccount and Role for the LB Pods (edit manually)
- RBAC is NOT generated from kubebuilder markers — `make manifests` does not produce RBAC files

### Never Remove Scaffold Markers
Do NOT delete `// +kubebuilder:scaffold:*` comments. CLI injects code at these markers.

### Keep Project Structure
Do not move files around. The CLI expects files in specific locations.

### Always Use CLI Commands
Always use `kubebuilder create api` and `kubebuilder create webhook` to scaffold. Do NOT create files manually.

### E2E Tests Require an Isolated Kind Cluster
The e2e tests are designed to validate the solution in an isolated environment (similar to GitHub Actions CI).
Ensure you run them against a dedicated [Kind](https://kind.sigs.k8s.io/) cluster (not your “real” dev/prod cluster).

### Branch Naming
Do not use `/` in branch names (e.g., `fix/my-feature`). The CI pipeline uses branch names as Docker image tags, and `/` is not valid in container image tags. Use hyphens instead: `fix-my-feature`.

## After Making Changes

**After editing `*_types.go` or markers:**
```
make generate   # Regenerate CRDs/webhooks (make manifests) and DeepCopy methods
```

**After editing `*.go` files:**
```
make lint-fix   # Auto-fix code style
make test       # Run unit tests
```

## CLI Commands Cheat Sheet

### Create API (your own types)
```bash
kubebuilder create api --group <group> --version <version> --kind <Kind>
```

### Deploy Image Plugin (scaffold to deploy/manage ANY container image)

Generate a controller that deploys and manages a container image (nginx, redis, memcached, your app, etc.):

```bash
# Example: deploying memcached
kubebuilder create api --group example.com --version v1alpha1 --kind Memcached \
  --image=memcached:alpine \
  --plugins=deploy-image.go.kubebuilder.io/v1-alpha
```

Scaffolds good-practice code: reconciliation logic, status conditions, finalizers, RBAC. Use as a reference implementation.


### Create Webhooks
```bash
# Validation + defaulting
kubebuilder create webhook --group <group> --version <version> --kind <Kind> \
  --defaulting --programmatic-validation

# Conversion webhook (for multi-version APIs)
kubebuilder create webhook --group <group> --version v1 --kind <Kind> \
  --conversion --spoke v2
```

### Controller for Core Kubernetes Types
```bash
# Watch Pods
kubebuilder create api --group core --version v1 --kind Pod \
  --controller=true --resource=false

# Watch Deployments
kubebuilder create api --group apps --version v1 --kind Deployment \
  --controller=true --resource=false
```

### Controller for External Types (e.g., from other operators)

Watch resources from external APIs (cert-manager, Argo CD, Istio, etc.):

```bash
# Example: watching cert-manager Certificate resources
kubebuilder create api \
  --group cert-manager --version v1 --kind Certificate \
  --controller=true --resource=false \
  --external-api-path=github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1 \
  --external-api-domain=io \
  --external-api-module=github.com/cert-manager/cert-manager
```

**Note:** Use `--external-api-module=<module>@<version>` only if you need a specific version. Otherwise, omit `@<version>` to use what's in go.mod.

### Webhook for External Types

```bash
# Example: validating external resources
kubebuilder create webhook \
  --group cert-manager --version v1 --kind Issuer \
  --defaulting \
  --external-api-path=github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1 \
  --external-api-domain=io \
  --external-api-module=github.com/cert-manager/cert-manager
```

## Testing & Development

```bash
make test              # Run unit tests (some packages use envtest: real K8s API + etcd)
make test-integration  # Run integration tests (need CAP_NET_ADMIN)
make check             # lint + fmt + vet + unit tests (also run by the pre-commit hook)
```

Most unit tests use the standard `testing` package with testify and the
controller-runtime fake client. envtest is used for CRD validation
(`api/v1alpha1/suite_test.go`), the L34Route webhook and router integration
tests. Ginkgo + Gomega are used in a few packages (`internal/webhook`,
`internal/controller/loadbalancer`, `internal/nfqlb`) and in `test/e2e`. Follow
the style of the package you are editing. See
[docs/development/testing.md](docs/development/testing.md) for all test layers.

## Deployment Workflow

```bash
# 1. Regenerate manifests
make manifests generate

# 2. Build & deploy (images are tagged $REGISTRY/<image>:$VERSION)
export REGISTRY=<registry> VERSION=<tag>
make controller-manager  # Build, tag and push; BUILD_STEPS="build tag" skips the push
                         # (then: kind load docker-image $REGISTRY/controller-manager:$VERSION)
make deploy              # cert-manager and Gateway API CRDs if missing, then CRDs, webhooks,
                         # RBAC and controller-manager into $NAMESPACE (meridio-2)

# 3. Test
kubectl apply -k config/samples/

# 4. Debug
kubectl logs -n meridio-2 deployment/meridio-2-controller-manager -c manager -f
```

`make deploy` installs only the control plane. The LB Pods use the images in
`config/templates/lb-deployment.yaml`, and a working data plane also needs a
secondary network and a BGP peer. For an end-to-end setup with locally built
images, use the e2e harness as described in [docs/INSTALL.md](docs/INSTALL.md).

### API Design

**Key markers for** `api/<version>/*_types.go`:

```go
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"

// On fields:
// +kubebuilder:validation:Required
// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:MaxLength=100
// +kubebuilder:validation:Pattern="^[a-z]+$"
// +kubebuilder:default="value"
```

- **Use** `metav1.Condition` for status (not custom string fields)
- **Use predefined types**: `metav1.Time` instead of `string` for dates
- **Follow K8s API conventions**: Standard field names (`spec`, `status`, `metadata`)

### Controller Design

**RBAC**: Do not add `+kubebuilder:rbac` markers. When a controller needs new
permissions, edit the hand-maintained RBAC files (see
[Hand-Maintained RBAC](#hand-maintained-rbac)).

**Implementation rules:**
- **Idempotent reconciliation**: Safe to run multiple times
- **Re-fetch before updates**: `r.Get(ctx, req.NamespacedName, obj)` before `r.Update` to avoid conflicts
- **Structured logging**: `log := log.FromContext(ctx); log.Info("msg", "key", val)`
- **Owner references**: Enable automatic garbage collection (`SetControllerReference`)
- **Watch secondary resources**: Use `.Owns()` or `.Watches()`, not just `RequeueAfter`
- **Finalizers**: Clean up external resources (buckets, VMs, DNS entries)

### Webhooks
- **Create all types together**: `--defaulting --programmatic-validation --conversion`
- **When`--force`is used**: Backup custom logic first, then restore after scaffolding
- **For multi-version APIs**: Use hub-and-spoke pattern (`--conversion --spoke v2`)
  - Hub version: Usually oldest stable version (v1)
  - Spoke versions: Newer versions that convert to/from hub (v2, v3)
  - Example: `--group crew --version v1 --kind Captain --conversion --spoke v2` (v1 is hub, v2 is spoke)

### Learning from Examples

The **deploy-image plugin** scaffolds a complete controller following good practices. Use it as a reference implementation:

```bash
kubebuilder create api --group example --version v1alpha1 --kind MyApp \
  --image=<your-image> --plugins=deploy-image.go.kubebuilder.io/v1-alpha
```

Generated code includes: status conditions (`metav1.Condition`), finalizers, owner references, events, idempotent reconciliation.

## Distribution Options

### Option 1: YAML Bundle (Kustomize)

```bash
# Generate dist/install.yaml from Kustomize manifests
make build-installer REGISTRY=<registry> VERSION=<tag>
```

**Key points:**
- The `dist/install.yaml` is generated from Kustomize manifests (CRDs, RBAC, Deployment)
- `dist/` is git-ignored, and the release workflow does not publish `install.yaml`
- Users only need `kubectl` to install (no additional tools required)

### Option 2: Helm Chart

Not set up in this project (there is no `dist/chart/`).

```bash
kubebuilder edit --plugins=helm/v2-alpha  # One-time, generates dist/chart/
# Users install: helm install my-release ./dist/chart/ --namespace <ns> --create-namespace
```

**Important:** If you add webhooks or modify manifests after initial chart generation:
1. Backup any customizations in `dist/chart/values.yaml` and `dist/chart/manager/manager.yaml`
2. Re-run: `kubebuilder edit --plugins=helm/v2-alpha --force`
3. Manually restore your custom values from the backup

### Publish Container Image

```bash
# Build, tag and push all images (controller-manager, stateless-load-balancer,
# router, network-sidecar, example-target) as <registry>/<image>:<version>
make REGISTRY=<registry> VERSION=<version>
```

## References

### Essential Reading
- **Kubebuilder Book**: https://book.kubebuilder.io (comprehensive guide)
- **controller-runtime FAQ**: https://github.com/kubernetes-sigs/controller-runtime/blob/main/FAQ.md (common patterns and questions)
- **Good Practices**: https://book.kubebuilder.io/reference/good-practices.html (why reconciliation is idempotent, status conditions, etc.)

### API Design & Implementation
- **API Conventions**: https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md
- **Operator Pattern**: https://kubernetes.io/docs/concepts/extend-kubernetes/operator/
- **Markers Reference**: https://book.kubebuilder.io/reference/markers.html

### Tools & Libraries
- **controller-runtime**: https://github.com/kubernetes-sigs/controller-runtime
- **controller-tools**: https://github.com/kubernetes-sigs/controller-tools
- **Kubebuilder Repo**: https://github.com/kubernetes-sigs/kubebuilder
