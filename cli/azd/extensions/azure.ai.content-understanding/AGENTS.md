# Content Understanding extension guidance

Follow the [shared extension guidance](../AGENTS.md) and the
[azd CLI style guide](../../docs/style-guidelines/azd-style-guide.md). The
following output conventions apply to `azd ai cu`.

## Terminal colors and output

| Message type | Color and style | Stream | When to use |
| --- | --- | --- | --- |
| Progress | Gray (`WithGrayFormat`) | `stderr` | Animate only on an interactive `stderr` terminal, outside JSON and debug modes. |
| Notice | Blue label (`WithHighLightFormat`, matching azd's `Suggestion:`), default-color details | `stderr` | Label routine outcomes such as `REUSED:` and `SKIPPED:`. Keep these more visible than progress without treating them as warnings. |
| Success | Green `SUCCESS:` label (`WithSuccessFormat`), default-color details | `stderr` | Confirm completion when the result does not already make it clear. |
| Warning | Yellow label (`WithWarningFormat`), default-color details | `stderr` | Describe a non-fatal problem, including input the user can correct in a prompt. |
| Error | Red label and message (azd error renderer) | `stderr` for standalone execution; azd host-owned otherwise | Return a structured error and exit nonzero. Never print a terminal error and return success. |
| Result | Preserve format-specific presentation | `stdout` | Keep `--pretty` rendering unchanged. Never add diagnostic text or ANSI styling to machine-readable results or saved artifacts. |

- Keep CU-owned diagnostics and prompt guidance on the injected `stderr`
  writer. A human-readable report or summary requested by the command is still
  a result, not a separate diagnostic.
- Use azd's shared color helpers, not raw ANSI color codes. Routine notices
  reuse azd's blue `Suggestion:` color; azd core uses gray for skipped status.
  Keep cyan for links.
- Respect azd's color settings, including `NO_COLOR`. Leave CU diagnostic
  text uncolored in explicit JSON and `none` modes. Keep meaningful labels
  when color is off.
- Do not probe for the terminal background. Check contrast in both light and
  dark themes. If a color is hard to read, prefer a bold label in the
  terminal's default foreground over a fixed white or black foreground.
- Format filesystem paths in messages with `localio.QuotePath`, not `%q`. It
  keeps single backslashes and switches to single quotes for paths that
  PowerShell (Windows) or bash and zsh (elsewhere) would expand, so users can
  paste the path literally.
- Let `azdext.Run` handle returned command errors; do not print duplicates or
  add styling to structured errors. The azd host controls where it renders
  those errors and may write them to `stdout`. Verify nonzero exit status and
  `stderr` output in a focused standalone failure test. Consumers should check
  the exit code before parsing results.
