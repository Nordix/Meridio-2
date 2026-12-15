# E2E Test Conventions

This document defines the naming, labelling and output conventions for the e2e
suites in `test/e2e`. The goal is a **uniform test report**: every spec name in
the published JUnit output follows the same grammar, and every failure carries
the same kind of context.

CI runs the specs with `--junit-report`, uploads the XML and publishes it with
`dorny/test-reporter`. A JUnit `testcase` name is the concatenation of the whole
container chain plus the leaf text, and everything written to `GinkgoWriter`
(including `By` steps) lands in that testcase's `system-out`. Naming and
printouts are therefore both report-visible — they are not just local style.

## 1. Spec tree shape

Every suite uses the same three levels:

```
<Suite Identity>  >  <Phase>  >  [<subject>] should <assertion>
```

Keeping the arity the same across suites is what makes JUnit names comparable.
Do not add a fourth level: if a phase needs sub-grouping (per protocol, per IP
family), fold the distinction into the leaf text instead — `Traffic > [IPv6]
should distribute TCP traffic across targets`, not `Traffic > IPv6 load
balancing > should distribute TCP traffic across targets`.

### Level 1 — suite identity

Sentence/Title Case as the name reads naturally, with no `E2E` and no
`Test Suite(s)` suffix: the Ginkgo suite is already called `e2e suite` and the
report is already an e2e report, so both are pure noise that pushes the
informative part of every JUnit name to the right. The name matches the
deployable topology the specs need, as exposed by `make deploy-<name>`:

```go
var _ = Describe("Shared App Network", Label(labelSuiteSharedAppnetwork, labelIPv4), Ordered, func() {
```

Where one file drives several topologies from a table, each table entry is its
own top-level tree — do not wrap them in a shared outer container, since that
adds a level to some suites and not others. Go has no package-level loop, so
build those trees from `init()`:

```go
func init() {
    for _, suite := range testCases {
        suite := suite
        Describe(suite.name, Label(suite.suiteLabel, labelIPv4), Ordered, func() {
            ...
        })
    }
}
```

### Level 2 — phase

Sentence case: capitalise the first word only (`Deployment`, `VIP advertisement`),
never Title-Case every word. Prefer this core vocabulary whenever it applies, so
that the same kind of assertion lands under the same phase name in every suite:

| Phase        | Contents                                                        |
| ------------ | --------------------------------------------------------------- |
| `Deployment` | control-plane convergence: conditions, resource counts, pod readiness |
| `Traffic`    | data-path verification: ICMP, TCP, UDP, SCTP                    |
| `Disruption` | deliberate fault injection                                      |
| `Recovery`   | state after a disruption has been undone                        |
| `Negative`   | assertions that something is correctly rejected or withdrawn     |
| `Comparison` | assertions that relate two previously measured outcomes          |

A suite may add its own phase when it genuinely has a domain-specific stage that
none of the above describes — `Authentication`, `Key rotation`,
`Detection with BFD`. Do not invent a synonym for a core phase.

One exception to the "fold the varying parameter into the leaf" rule below: the
scaling suite names a phase per transition (`Scale-out 2->3`, `Scale-in 31->2`)
rather than one reusable `Scale-out`. Each step declares a `BeforeAll` that
asserts the endpoint count it starts from, and Ginkgo runs every `BeforeAll` in
an `Ordered` container before that container's first spec — so two steps sharing
a phase would run the second step's precondition before the first had scaled
anything. The container boundary is load-bearing here, not cosmetic.

Do not append the suite name to a phase (`Deployment`, not `Deployment for MD5`)
— level 1 already carries it. Do not use a phase that merely restates the
subject (`Controller-manager`); put the subject in the leaf bracket instead.

Where a suite is a single scenario rather than a progression (`Any Port
Conversion`, `Resiliency`), omit the phase level: a one-spec suite with an
invented phase reads worse than the two-level name, and there is nothing to
group. Everything else uses all three levels.

### Level 3 — leaf

Third person `should …`, lowercase after the optional subject bracket:

```go
It("should be Accepted", ...)
It("should distribute TCP traffic across targets", ...)
```

When a spec is generated per gateway, VIP or IP family, the varying subject goes
in a **leading bracket** so the report groups and sorts predictably:

```go
It(fmt.Sprintf("[%s] should be Accepted", gw.name), ...)
It("[IPv6] should distribute TCP traffic across targets", ...)
```

Not mid-sentence (`should have gw-a1 Accepted`) and not trailing
(`BGP is Up gw-t1`). Where the parameterization is a clean matrix, prefer
`DescribeTable`/`Entry` and let Ginkgo format it.

Use the bracket only where specs are actually generated or would otherwise
collide. A single-gateway suite says `should have the Gateway Accepted`; there is
only one Gateway, so naming it adds nothing.

Avoid: `Gateway should be Accepted` (subject before the verb),
`baseline: all targets receive traffic` (prefix instead of grammar),
`does NOT create ENC` (shouting), `VIP is reachable via ICMP` (declarative),
`handles ping on gw-a1 VIP` (not a `should`).

## 2. Labels

Labels — not spec text — select what runs. Every top-level tree carries exactly
one `suite:<name>` label plus the IP families it exercises:

```go
Label(labelSuiteBFDDetection, labelIPv4)
```

Both come from the registry in `e2e_conventions_test.go`; never write the string
literal inline. `suite:<name>` matches the `make deploy-<name>` /
`make test-<name>` target so the topology a spec needs is unambiguous.

Selection is then uniform between local runs and CI:

```bash
make test-bfd-detection          # --label-filter='suite:bfd-detection'
make test-ipv4                   # --label-filter='ipv4'  (all IPv4 suites, parallel)
```

This replaces `--focus="<regex>"` on spec text. Focus matches a regex against
the concatenated spec name, so the Makefile's suite selection silently depended
on spec wording: renaming a `Describe` left the target matching nothing, which
Ginkgo reports as a successful run of zero specs. `--fail-on-empty` (set in
`GINKGO_OPTS`) now turns that into a failure, and labels remove the dependency
on wording altogether. Label filters also compose, which focus cannot:
`--label-filter='ipv4 && !suite:md5'`.

Ad-hoc selection by text is still available for local reproduction, at any
depth of the tree, since `GINKGO_FLAGS` is appended last:

```bash
make test-md5 GINKGO_FLAGS='--focus="key rotation"'
```

A `ReportAfterSuite` check in `e2e_conventions_test.go` fails the run if any spec
lacks a `suite:` label or carries more than one, so the contract cannot rot.

Suites that must never run on a CI runner (currently `openshift-crc`) carry a
suite label but no IP-family label.

Keep `Serial` on every tree that drives a shared topology or the shared VPN
gateway, so it is never co-scheduled under `ginkgo -p`.

## 3. Printouts

### `By` steps

Mandatory for any spec with more than one observable step — they are the only
breadcrumbs a reader gets from `system-out` when a spec fails in CI.

Lowercase gerund phrase describing an **action**, no trailing colon:

```go
By("scaling the target Deployment to 0 replicas")
By(fmt.Sprintf("cordoning node %s", node))
```

Not a header (`By("current pod->node placement:")`), not an assertion
(`By("BGP is still up")`), not past tense.

### Raw output

- Free-form dumps (logs, command output, measured values) go to
  `GinkgoWriter`.
- `utils.Run` logs the command it executes only when `E2E_TRACE=1` is set.
  Under 2-second `Eventually` polling, logging every `kubectl` invocation
  buried the actual failure in dozens of identical lines.

```bash
make test-bfd-detection E2E_TRACE=1     # per-command trace when debugging
```

- When a command fails, `utils.Run` returns a single-line error — command, exit
  status, and the one salient line of output — and writes the full output to
  `GinkgoWriter` separately. The previous `%w`-wrapped `*exec.ExitError`
  rendered through Gomega as the same message several times over, escaped,
  followed by a `ProcessState` and `rusage` dump, in the JUnit `failure`
  element where it is most read.

### Failure diagnostics

Every suite dumps data-plane diagnostics on failure. Register it once per
suite, next to the suite's other setup:

```go
e2eutils.DumpDiagnosticsOnFailure(e2eutils.DataPlaneDiagnostics{
    Namespace:   bfdNamespace,
    Gateways:    map[string][]string{bfdGateway: {bfdDG}},
    TargetLabel: "app=" + bfdTargetApp,
})
```

Suites driven by a table get it from the table instead, so a new entry is
covered without restating any names:

```go
e2eutils.DumpDiagnosticsOnFailure(suite.diagnostics())
```

The dump is read-only and runs only after a spec fails, so passing runs are
unaffected. It reports ENC readiness, target Pod placement, and the nfqlb
Maglev table per DistributionGroup — enough to separate "the control plane
thinks this endpoint is Ready" from "the data plane actually programmed it".
It does not currently cover BGP session state, neighbour tables, or secondary
interface addresses.

## 4. Timeouts

`SetDefaultEventuallyTimeout` and `SetDefaultEventuallyPollingInterval` are
**global and must be set in exactly one place** — `TestE2E`, from the constants
in `e2e_conventions_test.go`.

Calling them inside a container body does not scope them to that container:
container bodies all run during tree construction, so the calls are global
last-writer-wins. Suites that did this had their intended budgets silently
overwritten by whichever file happened to be initialized last.

Per-spec deviations are explicit at the assertion:

```go
Eventually(...).WithTimeout(30 * time.Second).Should(Succeed())
```

## 5. Adding a suite

1. Add the topology and its `deploy-`/`undeploy-` targets to the `Makefile`
   (see `suites/README.md` for addressing and VLAN allocation). Put the block in
   the `##@ IPv4 / Dual-stack / IPv6 suites` section for its family: suites with
   their own topology first, then suites reusing a shared topology, each under a
   `#---` divider naming the target.
2. Add a `labelSuite<Name>` constant to the registry in
   `e2e_conventions_test.go` and list it in `allSuiteLabels`.
3. Add a `test-<name>` target using `$(call run-specs,suite:<name>)`.
4. If the suite should run in CI, add it to `SUITES_IPV4`, `SUITES_DS` or
   `SUITES_IPV6` and give the tree the matching IP-family label.
5. Write the tree per sections 1–4 above.

Makefile help descriptions follow one grammar, so `make help` reads uniformly:

```
<suite>            Deploy and test <suite> suite.
deploy-<suite>     Deploy <topology> topology[ (shared)].
test-<suite>       Run e2e tests for <suite> suite[ (what it covers)].
undeploy-<suite>   Undeploy <topology> topology[ (shared)].
```

Name the *target* in the description, never a prose variant (`bgp suite`, not
`BGP VIP advertisement suite`) — the target name is what the reader types. For
suites reusing another suite's topology, name the topology actually deployed and
mark it `(shared)`, so it is obvious that `undeploy-` tears down infrastructure
other suites also use. The help column is 37 wide, which fits the longest target
name (`undeploy-separate-static-appnetwork`, 35) plus a two-space gutter.

Section order is `General`, `Cluster setup`, `IPv4 suites`, `IPv6 suites`,
`Dual-stack suites`, `CI aggregates`, `OpenShift CRC`. The IP-family order
(IPv4, IPv6, dual-stack) is the same in the `SUITES_*` variables and in the
`e2e.yaml` CI matrix.
