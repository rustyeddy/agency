# Agentic SDLC Workflow

## 1. Objectives and Principles

Automate substantial portions of the software development lifecycle
(SDLC) using role-specific agents coordinated by a persistent
orchestration layer.

The system should optimize **correctness first**, then cost and
execution speed. Roles may use different models, providers, or
deterministic tools according to their needs. Model assignments are
configurable rather than hardcoded.

Core principles:

- **Controlled autonomy:** Agents perform bounded tasks; the
  orchestrator controls state transitions and enforces policy.

- **Verifiable outcomes:** Test results, CI checks, and repository
  state take precedence over agent self-reports.

- **Provider independence:** Workflow definitions do not depend on a
  particular model or coding-agent runtime.

- **Isolation:** Agent execution is confined to explicitly authorized
  workspaces and targets.

- **Recoverability:** Workflows can resume after interruption without
  duplicating consequential actions.

- **Observability:** Record costs, timings, outcomes, failures, and
  human interventions at every stage.

### Environment

Initial assumptions: GitHub for source control, issues, pull requests,
and CI; Go for implementation of the orchestrator and example
projects. GitHub Projects, milestones, and release automation are
optional integrations.

## 2. Architecture and Roles

### Logical roles

| Role         | Responsibility                                                                   |
|--------------|----------------------------------------------------------------------------------|
| Orchestrator | Own workflow state, dispatch, policy enforcement, retries, and recovery.         |
| Planner      | Clarify requirements, identify dependencies, and propose an implementation plan. |
| Developer    | Implement changes, write tests, and perform local verification.                  |
| Validator    | Independently check acceptance criteria, regressions, and test evidence.         |
| Reviewer     | Review correctness, design, maintainability, security, and documentation.        |
| Documentor   | Prepare or verify documentation changes within the PR.                           |
| Merger       | Verify final gates and execute an authorized merge.                              |

These are logical responsibilities, not necessarily separate agents or
models. The Merger and many Validator checks should be implemented
with deterministic automation where possible.

### Orchestration controller

The controller:

1. Receives GitHub events or reconciles repository state periodically.

2. Loads persisted workflow state and checks whether the next
   transition is allowed.

3. Selects a role, runtime, provider, and model according to
   configurable policy.

4. Supplies a bounded context package and execution permissions.

5. Runs the task with timeout, retry, and budget limits.

6. Validates the structured result against actual artifacts and GitHub
   state.

7. Records evidence and metrics, then advances, retries, blocks, or
   escalates the workflow.

**The controller should be deterministic wherever practical.** LLMs
can make bounded judgments, but do not independently authorize merges,
releases, or target-system changes.

### Components

| Component             | Purpose                                                                 |
|-----------------------|-------------------------------------------------------------------------|
| GitHub adapter        | Webhooks/API for issues, PRs, checks, branches, and Projects.           |
| Workflow engine       | Persistent state machine, transitions, checkpoints, and recovery.       |
| Agent runner          | Launch and supervise role-specific agent processes.                     |
| Model router          | Select provider/model/runtime by policy and task complexity.            |
| Workspace manager     | Create isolated Git worktrees or containers; enforce target boundaries. |
| Artifact store        | Preserve plans, agent outputs, logs, and verification evidence.         |
| Metrics collector     | Capture cost, latency, quality, retries, and outcomes.                  |
| Policy/approval layer | Enforce permissions, budgets, human gates, and branch protection.       |

## 3. Agent Execution Contract

### Context and handoff

Provide only task-relevant context: issue and acceptance criteria,
repository guidance (`AGENTS.md`), relevant source files, prior
structured outputs, test evidence, and constraints. Avoid forwarding
complete agent conversations.

Every invocation returns a structured result with status (`completed`,
`blocked`, or `failed`), artifacts, evidence, blockers, and a
recommended next action. The orchestrator independently verifies
claims before advancing.

### Isolation and authorization

- Use a dedicated worktree or container for each development task.

- Identify the authorized repository, workspace, and execution target
  explicitly.

- Never modify the developer host when a VM or remote tester is the
  intended target.

- Restrict credentials, network access, and filesystem writes to the
  minimum required.

- Enforce merge and release permissions through GitHub and
  infrastructure controls, not prompts alone.

### Metrics

| Category          | Examples                                                                |
|-------------------|-------------------------------------------------------------------------|
| Cost              | Tokens, API spend, cost per completed issue.                            |
| Speed             | Stage duration, queue time, issue-to-merge time.                        |
| Quality           | Test failures, review iterations, regressions, escaped defects.         |
| Reliability       | Retries, timeouts, invalid outputs, provider failures.                  |
| Efficiency        | Verified completions and cost per successful outcome by model/provider. |
| Human involvement | Questions, approvals, interventions, waiting time.                      |

For each invocation, record role, model/provider, prompt/configuration
version, runtime/environment, timestamps, token usage, cost, outcome,
and links to artifacts. The goal is to determine **which model
provides the best verified outcome per dollar for each role**.

## 4. SDLC Workflow

Each phase below has an owner, expected output, and transition
rule. The workflow is a **persistent state machine with controlled
feedback loops**, not a one-way chain of prompts.

### Phase 1: Intake and issue readiness

**Owner:** Operator or issue creator; optionally Planner.

1. Capture the feature request or defect as a GitHub issue.

2. Include background, references, scope, constraints, and observable
   acceptance criteria.

3. Identify dependencies, priority, and relevant milestones or GitHub
   Project status if used.

4. Check that the issue is actionable; request missing information on
   the issue rather than guessing.

**Exit:** Issue is ready for planning or direct implementation. **If
blocked:** Wait for clarification and resume from the updated issue.

### Phase 2: Planning and assignment

**Owner:** Planner and assigned Developer; issue creator approves when
required.

1. Assign the issue and mark it **In Progress** when work begins.

2. Review acceptance criteria, repository guidance, and affected
   components.

3. Post clarifying questions to the issue. Continue the discussion
   until material ambiguities are resolved.

4. For complex or high-risk changes, prepare a plan covering approach,
   affected components, tests, dependencies, risks, and documentation.

5. Post the plan to the issue and obtain approval if the configured
   policy requires it.

**Exit:** Requirements and implementation approach are sufficiently
clear. **If rejected or incomplete:** Revise the plan or return to
Intake. Simple changes may skip a formal plan.

### Phase 3: Development

**Owner:** Developer.

1. Create a feature branch and isolated worktree from the intended
   base branch.

2. Define tests that demonstrate the acceptance criteria; where
   practical, establish that new tests fail before implementation.

3. Implement the change in small, reviewable increments.

4. Repeat **build → run → test → diagnose → modify** until local
   checks pass.

5. Update relevant documentation (`README.md`, user guides, ADRs,
   etc.) as part of the change, using the Documentor role if useful.

6. Commit and push changes; open a PR with summary, issue linkage,
   test evidence, and known limitations.

7. Use `Closes #123` when merging should close the issue, or `Refs
   #123` when it should remain open. Record or link the PR from the
   issue.

**Exit:** PR is open and ready for independent validation. **If
blocked:** Record the blocker and return to Planning or request human
assistance.

### Phase 4: Independent validation

**Owner:** Validator, using deterministic checks and LLM analysis
where needed.

1. Confirm the implementation addresses each acceptance criterion.

2. Check unit, integration, and regression results; add targeted
   verification where appropriate.

3. Examine static-analysis, security, and reproducible-build evidence
   where applicable.

4. Record findings with reproducible steps and links to evidence.

**Exit:** Validation passes. **If it fails:** Return findings to
Development; rerun affected checks after changes. Validation is not
satisfied solely by the Developer reporting success.

### Phase 5: Review and revision

**Owner:** Reviewer; Developer resolves findings.

1. Review the PR diff, tests, documentation, design, maintainability,
   and security implications.

2. Classify findings as **blocking**, **non-blocking**, or
   **approved**.

3. For blocking findings, Developer revises the PR and Reviewer
   rechecks the changes; rerun relevant validation.

4. For non-blocking findings, record whether they are addressed now or
   intentionally deferred. Do not silently discard them.

5. Obtain required approvals according to repository policy.

**Exit:** No unresolved blocking findings; required approvals are
present. **If repeated cycles exceed policy limits:** Escalate rather
than retry indefinitely.

### Phase 6: Pre-merge integration

**Owner:** GitHub CI and Merger.

1. Run required checks against the PR's proposed merge result,
   including build, tests, analysis, and security gates as configured.

2. Verify approvals, branch protection, issue linkage, and that checks
   apply to the current PR head or merge queue candidate.

3. Resolve merge conflicts and rerun invalidated checks when
   necessary.

4. Merge through GitHub, optionally using auto-merge or a merge queue
   once all gates pass.

**Exit:** PR is merged into the target branch. **If checks fail:**
Return to Development and subsequent validation/review as needed. No
agent may bypass required GitHub protections.

### Phase 7: Post-merge completion

**Owner:** Orchestrator, CI, and workspace manager.

1. Run post-merge CI on the resulting main-branch commit.

2. If successful, record the merged commit, update issue/project
   status, and confirm automatic issue closure where `Closes #123` was
   used.

3. Allow GitHub to delete the remote feature branch according to
   repository settings.

4. Remove the local worktree and branch **only after confirming that
   no unmerged work or needed artifacts remain**.

5. Refresh the local main branch if appropriate; do not automatically
   install software on the host.

**Exit:** Change is integrated, verified, and recorded. **If
post-merge CI fails:** Open or link a recovery issue, alert the
responsible party, and apply the configured fix-forward or revert
policy. A merged commit cannot simply be returned to pre-merge review.

### Phase 8: Optional release

**Owner:** Release automation or authorized operator.

When a release is requested or triggered by policy:

1. Confirm release scope, versioning rules, and required approvals.

2. Create a version tag on the approved commit.

3. Build and verify release artifacts; generate release notes and
   publish only to authorized destinations.

4. Record artifact provenance, checksums, and release outcome.

**Exit:** Release published and traceable, or blocked with a recorded
reason. A merged PR does **not** automatically imply a new version tag
or release.

### Phase 9: Operations and feedback

**Owner:** Operations/maintainers, with optional diagnostic agents.

Collect available runtime reliability, defect, and feature-usage
signals. Link operational findings to new issues. New bugs or
enhancement requests re-enter **Phase 1**; they do not reopen the
already-completed workflow execution.

**Observability is continuous across all phases**, not a separate step
that runs only at the end.

## 5. Workflow States and Recovery

Suggested states: `ready`, `planning`, `awaiting-clarification`,
`awaiting-approval`, `developing`, `validating`, `reviewing`,
`pre-merge`, `merged`, `post-merge-verification`, `completed`,
`blocked`, and `failed`. 

Release tracking can use a separate optional state machine.

Typical feedback paths:

- Intake/Planning → awaiting clarification → Planning.

- Validation failure → Development → Validation.

- Blocking review → Development → Validation as needed → Review.

- Pre-merge check failure or conflict → Development → required
  checks/review → Pre-merge.

- Post-merge failure → recovery issue or controlled revert/fix-forward
  process.

Every phase must define handling for agent crashes, provider
unavailability, timeouts, malformed outputs, test failures, merge
conflicts, repeated review rejection, and budget exhaustion. Use
bounded retries with backoff and configurable escalation thresholds
(for example, escalate after three unsuccessful attempts). Persist
checkpoints and use idempotency keys for operations such as PR
creation, commenting, merging, and publishing.

## 6. Operational Requirements and Open Decisions

Before implementation, decide:

- **Human approval policy:** Which plans, PRs, merges, and releases
  require explicit approval?

- **Routing policy:** Which models/providers are eligible for each
  role, and what are the cost and timeout limits?

- **State storage:** Where are execution state, event history, and
  artifact references persisted?

- **Concurrency:** How are parallel issues, shared files, and
  competing branches handled?

- **Trust boundaries:** Which tools, secrets, network destinations,
  hosts, and VMs may each agent access?

- **CI policy:** Which checks are mandatory, and what invalidates a
  prior approval or validation result?

- **Recovery policy:** When should the system retry, switch models,
  request help, revert, or stop?

- **Release policy:** What triggers tagging, packaging, installation,
  and publication?

Start with a single-issue workflow, explicit approval gates, isolated
worktrees, GitHub-native CI, and durable state. Add concurrency,
adaptive model routing, and release automation after the basic
workflow is reliable.
