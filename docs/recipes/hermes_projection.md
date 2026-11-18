# Recipe 2: Hermes Live Projection And Audience Policy

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture
Validation Tier: Tier 1 when adding or changing projection audience policies or migrations; Tier 2 for UI subscription updates

Use this recipe when repeated mount-time list reads cause network congestion, or when screens need live updates without manual polling.
Production lineage: ChooseChow per-record audience authorization (2026-09-08) and meal category projection migration (2026-11-01).

---

## When To Use Hermes Projections

Use a Hermes projection when:

- Multiple mounted components request the same list (for example, category pickers, active orders, live boards).
- Screens benefit from live deltas over the shared WebSocket after an initial HTTP snapshot.
- Brief bounded staleness (for example, one 2-second sweep) is acceptable and explicit fallback exists.

**WARNING**: Hermes is a stale-read projection. Never read Hermes to authorize writes, enforce transactional uniqueness, or reconcile financial balances. Always validate writes against PostgreSQL.

---

## Step 1: Prepare The Table For Projection

Add a migration giving the projected table three projection primitives:

1. A unique `id` column.
2. An `updated_at TIMESTAMPTZ` column with the shared update-timestamp bump trigger.
3. A tombstone trigger writing deleted row IDs and **audience-identifying columns** into `projection_tombstones`.

Why tombstones need audience columns: broadcasting deletes tenant-wide leaks membership of private records. Stamping each tombstone with the record's audience delivers deletes only to authorized subscribers.

---

## Step 2: Declare An Explicit Field Allowlist

Never project a whole SQL row (`SELECT *`).
List only safe display and audience columns in the projection fetcher.

- Keep password hashes, PIN hashes, provider subscription tokens, webhook secrets, and bank account details out of every projected field list.
- Stamp every record with the exact audience IDs required by Step 3 (for example, `customer_profile_id`, `merchant_profile_id`, `rider_id`).
- Keep inactive items with `is_active = false` if clients need to drop deactivated records live without stale fallbacks.

---

## Step 3: Register The Scope In `internal/startup/projection_audience.go`

**WARNING**: Foundation defaults to tenant-wide broadcast by design. In a single-tenant marketplace or multi-user application, an undeclared scope broadcasts every user's rows to every signed-in client. Client-side UI filters are not a security boundary.

Always configure `AudienceConfig.Strict = true` so undeclared scopes fail closed (403) at the first read:

```go
func ProjectionAudienceConfig() projectiongw.AudienceConfig {
	return projectiongw.AudienceConfig{
		Strict: true,
		Policies: map[string]projectiongw.AudiencePolicy{
			// Private multi-party records: only named parties receive snapshots and deltas.
			"marketplace/orders": {
				Mode:   projectiongw.AudiencePerRecord,
				Fields: []string{"customer_profile_id", "merchant_profile_id", "audience_ops"},
			},
			// Public-to-organization catalog data: explicit decision, never an omission.
			"menu/meal_categories": {
				Mode: projectiongw.AudienceTenant,
			},
		},
		ResolveCallerAudiences: resolveAudiencesFromVerifiedJWT,
	}
}
```

Follow four strict audience rules:

1. Resolve caller audiences strictly from verified JWT claims on the server. Never let a client name its own audience.
2. Refuse an unresolved identity rather than downgrading it to tenant-wide scope.
3. Keep separate markers for operator consoles (`audience_ops`) versus public-to-org records (`audience_public`), and omit `audience_ops` from private message bodies when operators should not read them.
4. Derive snapshot indexes from the audience policy so per-record reads do not degrade into full scans.

---

## Step 4: Roll Out Safely Without Breaking Older Clients

When migrating an existing RPC list command (like `menu:list_categories`) onto a projection:

1. Split unrelated server settings out of the list payload into a small cached session read.
2. Return the new record `id` from mutating commands so consoles show newly created rows immediately before the next sweep.
3. Keep the legacy read command functioning during rollout so older clients keep working.
4. Check `useProjectionReady` / `useProjectionHealth` in the frontend and fall back cleanly when the projection is warming or degraded.

---

## Step 5: Required Regression Tests And Checks

Every new or changed projection scope must include:

1. `TestProjectedFieldsCarryTheAudience` — fails if any `AudiencePerRecord` scope omits a required audience field from its projected column list.
2. `TestPerRecordAudienceFieldsExistOnTheRecord` — fails if the record builder drops an audience key.
3. A cross-user negative test proving User B cannot read User A's snapshots, deltas, or tombstones.
4. Automated checks:

```bash
make check-projection-audience
make check-fast
```

For freshness guarantees and read modes, see [Projection Freshness Contract](../projection_freshness_contract.md) and [Hermes Read Modes](../hermes_read_modes.md).
