# Mistral contract fixtures

These files are **synthetic**: they are derived only from Mistral's public
Beta Billing documentation and the sanitized structural shapes observed by the
operator. All values (amounts, percentages, identifiers, timestamps) are
invented; no live response, credential, account name, or real identifier was
used or committed.

- `budget.json` — shape of `GET /v1/billing/budget`: `api_budget` with its
  `month` window plus the duplicated top-level month summary, and an ignored
  `vibe_budget`. The adapter treats the first `month` window as authoritative,
  cross-checks the duplicate, and uses the reported `usage_percentage` for
  usage and remaining quota (the raw `used`/`amount` pair is validated but
  never replaces the reported percentage).
- `spending_limits.json` — shape of `GET /v1/billing/spending-limits/me`:
  owner `user.limits` and `api_keys[].limits` (identifiers are all-zero
  placeholders), filtered by the adapter to API-applicable products, with
  nullable `blocked.api`/`blocked.vibe` blocks.

The endpoints are Preview/Beta with documented schema inconsistencies; the
adapter fails closed on any mismatch, and this evidence is reviewed quarterly
(`ReviewBy` in the adapter's evidence records). These fixtures are replayed
through the real adapter by the contract suite's Mistral acceptance tests and
scanned for secrets; the suite itself remains opt-in and never targets live
configuration.
