# Security Policy

## Reporting a vulnerability

TIDED is maintained by `@veronaimars`. Report a security issue privately through the repository's **Security** tab ("Report a vulnerability"). Please do not post exploit details in a public issue.

Worth a private report: process-isolation escapes, SSRF/redirect bypasses, `robots.txt` bypasses, path traversal in the store, and budget-enforcement bypasses.

## Security boundaries enforced by design

- **No agent shell in the keeper:** TIDED serves bounded read-only views over stored content and never executes fetched content as instructions or commands (`docs/DESIGN.md` §2).
- **No root privileges:** The daemon and CLI operate strictly within the user's own session and store (`$TIDED_HOME` or user application-support path; R-27).
- **Binary payload withholding:** Binary modules (PDFs, archives, images, invalid UTF-8) are returned as metadata envelopes (`binary: true`, `sha256`, `bytes`, `content_type`) rather than raw text dumps.
- **Explicit fetch ceilings and politeness:** HTTP fetches enforce `robots.txt`, redirect limits, `https`-to-`http` downgrade refusal, per-origin rate limits, and `bytes_per_fetch` ceilings.
