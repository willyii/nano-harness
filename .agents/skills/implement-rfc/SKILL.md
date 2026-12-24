---
name: implement-rfc
description: >-
  Use this skill when the user asks to implement an approved RFC from `rfcs/`
  in nano-harness. Enforces the approval gate, milestone-based execution,
  spec-drift checks, verification, and RFC status close-out.
---

# Implement RFC

Turn an `Approved` RFC into clean, tested code while keeping the codebase and RFC in sync.

## Steps

1. **Verify the Approval Gate**
   - Read the target RFC in `rfcs/NNNN-*.md`.
   - Check its `Status` field.
   - If `Status` is **not** `Approved` (e.g., `Draft`, `Rejected`, `Superseded`), **stop immediately** and ask the user to review and approve the RFC before writing code.

2. **Load Project Context**
   - Read `AGENTS.md`, any prerequisite RFCs referenced by this RFC, and the relevant files in the repository.

3. **Execute via Swarm**
   - Always orchestrate RFC implementation using the `swarm` tool (first read the `swarm_pane` skill and write `plan.json` so the Swarm UI Overview stays up to date).
   - Set a clear swarm title (`swarm` `action: "title"`), spawn focused worker(s) (`swarm` `action: "add"`) to implement the RFC's **Implementation Plan** in order, and spawn an independent verifier/reviewer worker to audit compliance and re-run every acceptance check.
   - Stay strictly within scope — treat the RFC's **Non-Goals** as hard boundaries.
   - Keep code minimal, readable, and consistent with existing conventions.
   - Clean up workers (`swarm` `action: "kill"`) once all work is verified and landed.

4. **Handle Spec Drift Explicitly**
   - If implementation reveals a contradiction, missing detail, or significantly better interface that departs from the approved RFC:
     - Pause before changing the contract.
     - Explain the finding to the user and propose updating the RFC first.

5. **Verify Against Acceptance Criteria**
   - Execute every test, command, or check listed in the RFC's **Acceptance Criteria & Verification** section.
   - Confirm all checks pass and fix any failures before proceeding.

6. **Close Out the RFC**
   - Update the target RFC file:
     - Change `Status` from `Approved` to `Implemented`.
     - Update the `Updated` date.
     - Check off completed items in **Acceptance Criteria & Verification**.
     - Fill in **Implementation Notes** with key files added/modified, any minor adjustments, and follow-up ideas.
   - Update the RFC's status and `Updated` date in `rfcs/README.md`.

7. **Report Results**
   - Provide a concise summary of what was implemented, exact verification results, and any suggested next steps or follow-up RFCs.
