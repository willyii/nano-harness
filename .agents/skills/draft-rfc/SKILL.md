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

3. **Assign the Next RFC Number**
   - Check `rfcs/` and pick the next sequential 4-digit number (starting from `0001`).
   - Choose a short lowercase kebab-case filename: `rfcs/NNNN-<slug>.md`.

4. **Write the RFC (`Status: Draft`)**
   - Follow `rfcs/0000-template.md`.
   - Keep it crisp (target 1–2 pages):
     - Make **Non-Goals** explicit so future implementation stays tightly scoped.
     - Define concrete **interfaces, data structures, or file layouts** so an implementing agent does not have to guess.
     - Define concrete, runnable **Acceptance Criteria & Verification** checks.
     - Capture any remaining trade-offs under **Open Questions**.
   - Set `Status: Draft` and today's date for `Created` and `Updated`.

5. **Update the RFC Index**
   - Add a row for the new RFC to the index table in `rfcs/README.md` with status `Draft`.

6. **Stop for Human Review**
   - Do **not** write implementation code during this skill.
   - Summarize the core design, key trade-offs, and any remaining open questions, and ask the user to review or approve the RFC.
