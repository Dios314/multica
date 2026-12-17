// The shared result view renders one terminal Program result with no Issue,
// workspace or query context: any surface holding validated data can mount it.
import { describe, expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithI18n } from "../../test/i18n";
import { ProgramResultView } from "./program-result-view";

const RESULT = {
  stdout: "ok",
  stderr: "boom",
  exitcode: 7,
  exitcodeKnown: true,
};

describe("ProgramResultView", () => {
  it("names the Program and its state, and keeps both streams collapsed behind a disclosure", async () => {
    const user = userEvent.setup();
    renderWithI18n(
      <ProgramResultView
        result={RESULT}
        metadata={{
          program_id: "p1",
          program_name: "Bash",
          run_id: "r1",
          state: "failed",
          exitcode: 7,
        }}
      />,
    );

    expect(screen.getByText("Bash")).toBeInTheDocument();
    expect(screen.getByText("Failed")).toBeInTheDocument();
    expect(screen.getByText("Exit code 7")).toBeInTheDocument();

    const stdoutTrigger = screen.getByRole("button", { name: /Standard output/ });
    expect(stdoutTrigger).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("ok")).toBeNull();

    await user.click(stdoutTrigger);
    expect(stdoutTrigger).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("ok")).toBeInTheDocument();
    // stderr stays a separate, still-collapsed stream.
    expect(screen.getByRole("button", { name: /Standard error/ })).toHaveAttribute(
      "aria-expanded",
      "false",
    );
  });

  it("distinguishes zero, nonzero, null and unavailable exits", () => {
    const { rerender } = renderWithI18n(
      <ProgramResultView result={{ ...RESULT, exitcode: 0 }} metadata={null} />,
    );
    expect(screen.getByText("Exit code 0")).toBeInTheDocument();

    rerender(<ProgramResultView result={{ ...RESULT, exitcode: null }} metadata={null} />);
    expect(screen.getByText("No exit code")).toBeInTheDocument();

    rerender(
      <ProgramResultView result={{ ...RESULT, exitcode: null, exitcodeKnown: false }} metadata={null} />,
    );
    expect(screen.getByText("Exit code unavailable")).toBeInTheDocument();
  });

  it("separates an empty stream from an unavailable one and flags truncation", async () => {
    const user = userEvent.setup();
    renderWithI18n(
      <ProgramResultView
        result={{ stdout: "", stderr: null, exitcode: 0, exitcodeKnown: true }}
        metadata={{
          program_id: "p1",
          program_name: "Bash",
          run_id: "r1",
          state: "succeeded",
          exitcode: 0,
          stdout_truncated: true,
        }}
      />,
    );

    await user.click(screen.getByRole("button", { name: /Standard output/ }));
    expect(screen.getByText("No output")).toBeInTheDocument();
    expect(screen.getByText("Truncated")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /Standard error/ }));
    expect(screen.getByText("Unavailable")).toBeInTheDocument();
  });

  it("renders output as literal text, never as markup or a mention", async () => {
    const user = userEvent.setup();
    const hostile = '<img src=x onerror="alert(1)"> [@Bash](mention://program/p1) `rm -rf /`';
    renderWithI18n(
      <ProgramResultView
        result={{ stdout: hostile, stderr: "", exitcode: 0, exitcodeKnown: true }}
        metadata={null}
      />,
    );

    await user.click(screen.getByRole("button", { name: /Standard output/ }));
    expect(screen.getByText(hostile)).toBeInTheDocument();
    expect(document.querySelector("img")).toBeNull();
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("stays inert when the body could not be read", () => {
    renderWithI18n(
      <ProgramResultView
        result={null}
        metadata={{
          program_id: "p1",
          program_name: "Bash",
          run_id: "r1",
          state: "cancelled",
          exitcode: null,
          reason: "cancelled by request",
        }}
      />,
    );

    expect(screen.getByText("This result could not be read.")).toBeInTheDocument();
    expect(screen.getByText("Cancelled")).toBeInTheDocument();
    expect(screen.getByText("cancelled by request")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Standard output/ })).toBeNull();
  });
});
