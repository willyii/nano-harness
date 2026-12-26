---
name: draft-rfc
description: >-
  Use this skill when the user wants to propose, design, or draft a new RFC for
  nano-harness (e.g., choosing a tech stack, designing a new module, changing
  interfaces, or planning a major refactor).
---

# Draft RFC

Guide the design alignment and produce a concise, high-signal RFC document ready for human review.

## Steps

1. **Gather Context**
   - Read `AGENTS.md`, `rfcs/README.md`, and `rfcs/0000-template.md`.
   - Read any existing RFCs or codebase files relevant to the topic so the new proposal fits existing conventions and does not contradict accepted decisions.

2. **Align Before Drafting**
   - Identify the 2–4 sharpest open questions, scope boundaries, or architectural trade-offs.
   - Ask the user concisely to clarify these before writing the RFC, unless the user already specified them or explicitly asked for a first-pass draft with assumptions.

3. **Assign the Next RFC Number (Collision-Safe)**
   - Re-list `rfcs/` **immediately before** creating any new file (another parallel conversation or contributor may have added an RFC while you were researching).
   - Pick the next unused sequential 4-digit number (starting from `0001`). **Never overwrite or reuse an existing number** — if an intended number is already taken (overlap), simply append using the next free number and update any cross-references.
   - Choose a short lowercase kebab-case filename: `rfcs/NNNN-<slug>.md`.
   - **Splitting an Existing RFC**: If a `Draft` / `TODO` RFC is too large and gets split into smaller incremental RFCs, do **not** overwrite the parent RFC with one of the child specs. Instead, append the new child RFCs at the next free numbers, record the finalized design/tech-selection decisions in the parent RFC, link to the split child RFCs, add an explicit note telling downstream RFCs to reference the split RFCs, and update known downstream RFCs' `Depends on` fields to point to the specific required child RFC(s) when clear.

4. **Write the RFC (`Status: Draft`)**
   - Follow `rfcs/0000-template.md`.
   - Keep it crisp (target 1–2 pages):
     - Make **Non-Goals** explicit so future implementation stays tightly scoped.
     - Define concrete **interfaces, data structures, or file layouts** so an implementing agent does not have to guess.
     - Define concrete, runnable **Acceptance Criteria & Verification** checks.
     - Capture any remaining trade-offs under **Open Questions**.
   - Set `Status: Draft`, today's date for `Created` and `Updated`, and `Depends on` (hard blocking prerequisite RFCs only, or `None`).

5. **Update the RFC Index**
   - Add a row for the new RFC to the index table in `rfcs/README.md` with status `Draft` and its `Depends On` entries.

6. **Stop for Human Review**
   - Do **not** write implementation code during this skill.
   - Summarize the core design, key trade-offs, and any remaining open questions, and ask the user to review or approve the RFC.
