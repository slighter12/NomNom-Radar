---
status: proposed
---

# GitHub Actions reach GCP through WIF by impersonating the role service accounts

The candidate publisher, release deployer, and operations operator stop using
long-lived JSON keys. Each workflow exchanges its GitHub OIDC token through
Workload Identity Federation (WIF) and impersonates the existing role-specific
service account. The service accounts and their IAM grants stay unchanged, so
the role separation in `docs/operations.md` "Identities and Configuration"
carries over as is. Only how a workflow signs in changes.

Trust is bound per role, not per repository:

- Each provider admits only tokens whose numeric `repository_owner_id` and
  `repository_id` match this repository. Name claims are not used, because a
  deleted or renamed repository name can be claimed by someone else.
- Each service account trusts only its own workflow file on `main`, through
  `job_workflow_ref`. The release deployer and operations operator also
  require the matching Environment, so the Environment approval gate still
  decides who can obtain a prod identity.
- The candidate publisher trusts `ci.yml@refs/heads/main`. This is also the
  attestation signer identity in ADR 0001, including when version publication
  calls `ci.yml` as a reusable workflow.
- The prod release deployer trusts both `release-cloud-run.yml` and
  `version-images.yml`, because ADR 0002 has version publication reuse the
  prod release identity instead of adding one.

Dev and prod each keep their pool and provider in their own project. The prod
provider admits only prod Environment tokens.

## Considered Options

**Direct resource access to WIF principals** is the option Google and
`google-github-actions/auth` prefer. We did not take it. It would re-grant every
role on every resource to principal sets and retire the role service accounts,
which is a larger and harder-to-reverse change. Not every Google Cloud API
accepts principal sets, and direct access tokens last at most 10 minutes
against a 90-minute release job. Impersonation is a supported path and removes
the long-lived keys, which is the goal here. Revisit if Google restricts
impersonation, or if per-resource audit of the calling workflow becomes a
requirement.

**A dedicated project for pools and providers** is Google's recommendation. It
separates the people who manage workloads from the people who manage trust.
With one maintainer, that separation has no practical effect. The per-project
layout is safe only while no role service account holds IAM or WIF pool
administration in its own project. Otherwise a merged malicious workflow could
widen its own trust. Acceptance checks this with `gcloud`. Revisit when
another maintainer or an organization owns either project.

## Consequences

ADR 0001's ordering stays in force: candidates still get their SHA tag only
after attestation. WIF removes the long-lived candidate key that ADR 0001
describes, but ADR 0001 already rules this out as grounds for tagging before
attestation.
