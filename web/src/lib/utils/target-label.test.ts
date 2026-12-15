import { describe, expect, it } from "vitest";
import { targetLabel } from "./target-label";

describe("targetLabel", () => {
  it("returns owner/repo for a repository URL", () => {
    expect(targetLabel("https://github.com/acme-corp/runnero")).toBe("acme-corp/runnero");
  });
  it("returns the org name for an organization URL", () => {
    expect(targetLabel("https://github.com/acme-corp")).toBe("acme-corp");
  });
  it("ignores a trailing slash", () => {
    expect(targetLabel("https://github.com/acme-corp/runnero/")).toBe("acme-corp/runnero");
    expect(targetLabel("https://github.com/acme-corp/")).toBe("acme-corp");
  });
  it("strips a .git suffix", () => {
    expect(targetLabel("https://github.com/acme-corp/runnero.git")).toBe("acme-corp/runnero");
  });
  it("falls back to the URL without scheme for other hosts", () => {
    expect(targetLabel("https://git.example.com/team/repo/")).toBe("git.example.com/team/repo");
  });
  it("treats www.github.com like github.com", () => {
    expect(targetLabel("https://www.github.com/o/r")).toBe("o/r");
  });
  it("keeps only owner/repo for a nested path", () => {
    expect(targetLabel("https://github.com/o/r/tree/main")).toBe("o/r");
  });
  it("handles a port, an uppercase host, http:// and surrounding whitespace", () => {
    expect(targetLabel("https://github.com:443/o/r")).toBe("o/r");
    expect(targetLabel("https://GitHub.com/o/r")).toBe("o/r");
    expect(targetLabel("http://github.com/o/r")).toBe("o/r");
    expect(targetLabel("  https://github.com/o/r  ")).toBe("o/r");
  });
  it("leaves scheme-less and scp-style inputs verbatim", () => {
    expect(targetLabel("github.com/o/r")).toBe("github.com/o/r");
    expect(targetLabel("git@github.com:o/r")).toBe("git@github.com:o/r");
  });
  it("falls back for a host-only URL", () => {
    expect(targetLabel("https://github.com")).toBe("github.com");
  });
  it("returns garbage input unchanged", () => {
    expect(targetLabel("not a url")).toBe("not a url");
    expect(targetLabel("")).toBe("");
  });
});
