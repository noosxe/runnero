/**
 * Short, readable label for a pool target URL: `owner/repo` for a repository
 * URL, `owner` for an organization URL. The scheme and host are stripped, as
 * are a trailing slash and a `.git` suffix. Anything that does not parse as an
 * http(s) URL with a path falls back to the input without its scheme.
 */
export function targetLabel(url: string): string {
  const raw = url.trim();
  const fallback = raw.replace(/^[a-z][a-z0-9+.-]*:\/\//i, "").replace(/\/+$/, "") || raw;
  try {
    const u = new URL(raw);
    if (u.protocol !== "http:" && u.protocol !== "https:") return fallback;
    const segments = u.pathname
      .split("/")
      .filter(Boolean)
      .map((s) => s.replace(/\.git$/, ""));
    if (segments.length === 0) return fallback;
    if (u.hostname.toLowerCase().replace(/^www\./, "") !== "github.com") return fallback;
    return segments.slice(0, 2).join("/");
  } catch {
    return fallback;
  }
}
