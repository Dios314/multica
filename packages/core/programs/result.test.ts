// @vitest-environment node
import { describe, expect, it } from "vitest";
import { parseProgramResultBody } from "./result";

describe("parseProgramResultBody", () => {
  it("reads the exact three-key body", () => {
    expect(parseProgramResultBody('{"stdout":"ok","stderr":"boom","exitcode":0}')).toEqual({
      stdout: "ok",
      stderr: "boom",
      exitcode: 0,
      exitcodeKnown: true,
    });
  });

  it("keeps empty streams, a nonzero exit and a null exit distinct", () => {
    expect(parseProgramResultBody('{"stdout":"","stderr":"","exitcode":7}')).toEqual({
      stdout: "",
      stderr: "",
      exitcode: 7,
      exitcodeKnown: true,
    });
    expect(parseProgramResultBody('{"stdout":"","stderr":"","exitcode":null}')).toEqual({
      stdout: "",
      stderr: "",
      exitcode: null,
      exitcodeKnown: true,
    });
  });

  it("marks a missing or unusable exitcode as unavailable rather than null", () => {
    expect(parseProgramResultBody('{"stdout":"ok","stderr":""}')).toEqual({
      stdout: "ok",
      stderr: "",
      exitcode: null,
      exitcodeKnown: false,
    });
    expect(parseProgramResultBody('{"stdout":"ok","stderr":"","exitcode":"0"}')?.exitcodeKnown).toBe(false);
  });

  it("marks a missing or non-string stream as unavailable", () => {
    expect(parseProgramResultBody('{"stdout":12,"exitcode":0}')).toEqual({
      stdout: null,
      stderr: null,
      exitcode: 0,
      exitcodeKnown: true,
    });
  });

  it("rejects anything that is not a result body so it stays inert", () => {
    for (const content of [
      "not json",
      "[]",
      '"a string"',
      "42",
      "null",
      "{}",
      '{"status":"done"}',
      '{"exitcode":1.5}',
    ]) {
      expect(parseProgramResultBody(content)).toBeNull();
    }
  });
});
