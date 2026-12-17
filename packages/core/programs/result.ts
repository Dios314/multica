/**
 * The three-key Program result body carried by a trusted result comment:
 * `{"stdout":"…","stderr":"…","exitcode":0}`. Parsing is deliberately strict
 * about the shape and lenient about missing fields: a body that is not a JSON
 * object with at least one usable key reads as `null` so a malformed or
 * lookalike comment stays inert instead of rendering as a result.
 */
export interface ProgramResultBody {
  /** Literal stream text; `null` when the body carried no usable stream. */
  stdout: string | null;
  stderr: string | null;
  /** Normal exit code; `null` when the Run ended without one. */
  exitcode: number | null;
  /** False when the body carried no usable `exitcode` field at all. */
  exitcodeKnown: boolean;
}

function readStream(value: unknown): string | null {
  return typeof value === "string" ? value : null;
}

export function parseProgramResultBody(content: string): ProgramResultBody | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(content);
  } catch {
    return null;
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return null;

  const record = parsed as Record<string, unknown>;
  const stdout = readStream(record.stdout);
  const stderr = readStream(record.stderr);
  const rawExit = record.exitcode;
  const exitIsNumber = typeof rawExit === "number" && Number.isInteger(rawExit);
  const exitIsNull = rawExit === null;
  const hasAnyKey =
    typeof record.stdout === "string" ||
    typeof record.stderr === "string" ||
    exitIsNumber ||
    exitIsNull;
  if (!hasAnyKey) return null;

  return {
    stdout,
    stderr,
    exitcode: exitIsNumber ? (rawExit as number) : null,
    exitcodeKnown: exitIsNumber || exitIsNull,
  };
}
