// Director approval flow e2e test (bd orcha-vd53, updated orcha-4ted).
//
// Drives the permission banner UI end-to-end: exercises click handlers,
// spinner-disable logic, and banner-dismiss behavior.
//
// The permission banner replaced the inline PermissionBubble (orcha-4ted).
// It is rendered as a sticky strip at the top of the conversation pane with
// data-testid="director-permission-banner". After a decision it disappears
// rather than collapsing to a one-liner.
//
// Prereq: the bash harness (tests/director_approval_e2e.sh) has already:
//   1. Started an orcha daemon at ORCHA_WEB_URL.
//   2. Created two director sessions whose claude processes have emitted a
//      permission_request and are currently in status="attention".
//   3. Exported TEST_ALLOW_SESSION_ID, TEST_DENY_SESSION_ID,
//      TEST_ALLOW_LABEL, and TEST_DENY_LABEL.
//
// This spec does NOT start the server; the harness owns process lifecycle.

const { test, expect } = require('@playwright/test');

const ALLOW_SESSION_ID = process.env.TEST_ALLOW_SESSION_ID || '';
const DENY_SESSION_ID  = process.env.TEST_DENY_SESSION_ID  || '';
const ALLOW_LABEL      = process.env.TEST_ALLOW_LABEL      || '';
const DENY_LABEL       = process.env.TEST_DENY_LABEL       || '';

// Run serially: both tests mutate live session state; parallelism would race.
test.describe.serial('director approval flow', () => {
  test.beforeAll(() => {
    if (!ALLOW_SESSION_ID) throw new Error('TEST_ALLOW_SESSION_ID env var is not set');
    if (!DENY_SESSION_ID)  throw new Error('TEST_DENY_SESSION_ID env var is not set');
    if (!ALLOW_LABEL)      throw new Error('TEST_ALLOW_LABEL env var is not set');
    if (!DENY_LABEL)       throw new Error('TEST_DENY_LABEL env var is not set');
  });

  // Navigate to a director session by clicking its sidebar entry.
  // The harness sets a unique label (e.g. "e2e-allow-20260507-063004") so
  // the sidebar entry is unambiguous regardless of when the session was created.
  async function openSession(page, label) {
    await page.goto('/');
    // Sidebar polls every 5s; wait up to 15s for the labelled entry to appear.
    const entry = page.getByText(label, { exact: true }).first();
    await expect(entry).toBeVisible({ timeout: 15_000 });
    await entry.click();
  }

  // ── Scenario 1: Allow ──────────────────────────────────────────────────────

  test('Allow dismisses banner and flips session status away from attention', async ({ page, request }) => {
    test.setTimeout(180_000);

    await openSession(page, ALLOW_LABEL);

    // Wait for the top permission banner to render.
    // The banner is a sticky strip above the scroll area identified by testid.
    const banner = page.locator('[data-testid="director-permission-banner"]');
    await expect(banner).toBeVisible({ timeout: 90_000 });
    await expect(banner.getByText('Approval needed')).toBeVisible();

    // Sidebar attention tint: session must be in "attention" before we click.
    {
      const resp = await request.get(`/api/director/sessions/${ALLOW_SESSION_ID}`);
      const body = await resp.json();
      expect(body.status, 'session should be in attention before Allow').toBe('attention');
    }

    // Buttons must be enabled and present before clicking.
    const allowBtn = banner.getByRole('button', { name: 'Allow' });
    await expect(allowBtn).toBeEnabled();

    await allowBtn.click();

    // Banner disappears after the decision (optimistic status update clears it).
    await expect(
      banner,
      'permission banner should disappear after Allow',
    ).not.toBeVisible({ timeout: 10_000 });

    // Session status leaves "attention" within 15s.
    await expect(async () => {
      const resp = await request.get(`/api/director/sessions/${ALLOW_SESSION_ID}`);
      const { status } = await resp.json();
      expect(status, 'status should leave attention after Allow').not.toBe('attention');
    }).toPass({ timeout: 15_000, intervals: [500] });

    // Status badge in the session header should no longer say "awaiting input".
    await expect(
      page.getByText('awaiting input').first(),
      'status badge should not say "awaiting input" after Allow',
    ).not.toBeVisible({ timeout: 10_000 });

    // Assistant follow-up: wait up to 30s for the session to produce output
    // (status moves to active/idle after RespondPermission).
    await expect(async () => {
      const resp = await request.get(`/api/director/sessions/${ALLOW_SESSION_ID}/messages?since=0`);
      const { messages } = await resp.json();
      const hasAssistant = (messages || []).some(m => m.type === 'assistant');
      expect(hasAssistant, 'at least one assistant message should appear').toBe(true);
    }).toPass({ timeout: 30_000, intervals: [2_000] });
  });

  // ── Scenario 2: Deny ───────────────────────────────────────────────────────

  test('Deny dismisses banner and flips session status away from attention', async ({ page, request }) => {
    test.setTimeout(180_000);

    await openSession(page, DENY_LABEL);

    // Wait for the top permission banner.
    const banner = page.locator('[data-testid="director-permission-banner"]');
    await expect(banner).toBeVisible({ timeout: 90_000 });
    await expect(banner.getByText('Approval needed')).toBeVisible();

    // Session must still be in attention before we click.
    {
      const resp = await request.get(`/api/director/sessions/${DENY_SESSION_ID}`);
      const body = await resp.json();
      expect(body.status, 'session should be in attention before Deny').toBe('attention');
    }

    const denyBtn = banner.getByRole('button', { name: 'Deny' });
    await expect(denyBtn).toBeEnabled();

    await denyBtn.click();

    // Banner disappears after the decision.
    await expect(
      banner,
      'permission banner should disappear after Deny',
    ).not.toBeVisible({ timeout: 10_000 });

    // Session status leaves "attention" within 15s.
    await expect(async () => {
      const resp = await request.get(`/api/director/sessions/${DENY_SESSION_ID}`);
      const { status } = await resp.json();
      expect(status, 'status should leave attention after Deny').not.toBe('attention');
    }).toPass({ timeout: 15_000, intervals: [500] });

    // Status badge should no longer say "awaiting input".
    await expect(
      page.getByText('awaiting input').first(),
      'status badge should not say "awaiting input" after Deny',
    ).not.toBeVisible({ timeout: 10_000 });

    // Assistant follow-up: claude should acknowledge the denial within 30s.
    await expect(async () => {
      const resp = await request.get(`/api/director/sessions/${DENY_SESSION_ID}/messages?since=0`);
      const { messages } = await resp.json();
      const hasAssistant = (messages || []).some(m => m.type === 'assistant');
      expect(hasAssistant, 'at least one assistant message should appear after denial').toBe(true);
    }).toPass({ timeout: 30_000, intervals: [2_000] });
  });
});
