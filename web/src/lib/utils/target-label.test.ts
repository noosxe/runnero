import { describe, expect, it } from "vitest";
import { targetLabel } from "./target-label";

describe("targetLabel", () => {
  it("returns owner/repo for a repository URL", () => {
    expect(targetLabel("https://github.com/noosxe/runnero")).toBe("noosxe/runnero");
  });
  it("returns the org name for an organization URL", () => {
    expect(targetLabel("https://github.com/acme-corp")).toBe("acme-corp");
  });
  it("ignores a trailing slash", () => {
    expect(targetLabel("https://github.com/noosxe/runnero/")).toBe("noosxe/runnero");
    expect(targetLabel("https://github.com/acme-corp/")).toBe("acme-corp");
  });
  it("strips a .git suffix", () => {
    expect(targetLabel("https://github.com/noosxe/runnero.git")).toBe("noosxe/runnero");
  });
  it("falls back to the URL without scheme for other hosts", () => {
    expect(targetLabel("https://git.example.com/team/repo/")).toBe("git.example.com/team/repo");
  });
  it("falls back for a host-only URL", () => {
    expect(targetLabel("https://github.com")).toBe("github.com");
  });
  it("returns garbage input unchanged", () => {
    expect(targetLabel("not a url")).toBe("not a url");
    expect(targetLabel("")).toBe("");
  });
});
