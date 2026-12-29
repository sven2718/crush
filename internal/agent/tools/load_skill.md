Load an available skill as persistent system instructions.

The system prompt's `<available_skills>` block lists each skill's name, description, and location.  Each `<description>` is a TRIGGER that tells you *when* the skill applies; it is not the skill itself.  Use `load_skill` to activate the full `SKILL.md` body as persistent system instructions — once loaded, the skill stays loaded for the rest of the session and its instructions appear under `<loaded_skills>` from the next model step onward.

Prefer `load_skill` over reading the `SKILL.md` file with `view`: loading gives the instructions persistent system-level authority, whereas `view` leaves ordinary tool output that carries less authority and may be summarized away.

<usage>
- Pass `name` exactly as it appears in `<available_skills>` (case-sensitive).
- Idempotent: loading an already-loaded skill is a no-op.
- Loaded skills persist for the whole session.  A forked session inherits its parent's loaded set.
- Effect is immediate: the SKILL.md body becomes active system instructions for the next model step, including subsequent tool-call sequences within the same turn.
</usage>

<errors>
- Unknown name -> soft error, retry with the correct name from `<available_skills>`.
- A skill with `disable-model-invocation: true` cannot be loaded by the model; only user `/skill` commands can load it.
</errors>
