# Security Policy

## Supported versions

| Version | Supported |
| :--- | :--- |
| `main` (latest) | Yes |
| Older tags | No |

Only the latest commit on `main` receives security fixes before the first release.

## Reporting a vulnerability

Report a vulnerability privately through [GitHub Security Advisories](https://github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/security/advisories/new). Do not open a public issue.

Include:

- the vulnerability and the affected component: an HTTP route, the identity checks, a row-level security policy, the evidence log, sealing, an outbox payload, an event consumer or the cache;
- steps to reproduce;
- the impact: tenant data leakage, a row-level security bypass, privilege escalation, a broken evidence chain or denial of service;
- any suggested fix or workaround.

### Response timeline

| Step | Target |
| :--- | :--- |
| Acknowledgement | 48 hours |
| Severity assessment | 5 business days |
| Patch release, critical or high | 14 days |
| Public disclosure | After the patch ships |

## Sensitive areas

- **Row-level security.** Every tenant-scoped table forces row-level security on the setting `app.tenant_id` (LLD §3.2). The database library sets it transaction-local from the verified identity. A session-level setting would leak a tenant across pooled connections.
- **Identity headers.** The service trusts the gateway's identity headers only after its own checks (LLD §12.4). Internal routes under `/api/v1/internal` admit only the system caller and the mesh principals each route names (LLD §12.9).
- **Fresh authentication.** Six routes require a recent sign-in through `x-auth-time` (LLD §12.8).
- **Evidence log.** Each Tender's entries form a hash chain. An entry written outside the transaction of its change, or a chain that verifies as broken, is an integrity incident (LLD §10.5).
- **Sealing and keys.** Sealed artifacts are signed and timestamped, and erasure keys live in the transit engine. A key destroyed for erasure must never return (LLD §12.14, §20.4).
- **Outbox payloads.** Event payloads cross tenant boundaries in shared infrastructure, so they carry only what LLD §6.2 lists.

## Dependency vulnerabilities

`govulncheck` (`make vuln-check`) and OWASP Dependency-Check run on every CI run, and Trivy scans the image. Report a vulnerable transitive dependency through the advisory process above.
