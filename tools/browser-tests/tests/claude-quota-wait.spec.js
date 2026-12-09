// Claude usage-limit menu, against a live isolated orcha daemon (bdd
// orcha-zgnc2r). Driven by tests/claude_quota_wait_e2e.sh, which starts the
// daemon, the fake claude panes and the mocked usage endpoint, and runs these
// tests one phase at a time with --grep. Skipped unless the harness set the
// QUOTA_* variables, so a plain `npm test` never needs a daemon in this state.
//
// Environment:
//   QUOTA_WORKER_CARD    card whose worker pane shows the usage-limit menu
//   QUOTA_PERMISSION_CARD  card whose worker pane shows a tool-permission menu
//   QUOTA_DIRECTOR_LABEL label of the Director session on the usage-limit menu
//   QUOTA_PHASE_DIRECTOR_USAGE  "limited" | "below": usage the daemon serves

const { test, expect } = require('@playwright/test')

const WORKER = process.env.QUOTA_WORKER_CARD
const PERMISSION = process.env.QUOTA_PERMISSION_CARD
const DIRECTOR_LABEL = process.env.QUOTA_DIRECTOR_LABEL

test.skip(!WORKER || !PERMISSION || !DIRECTOR_LABEL, 'run through tests/claude_quota_wait_e2e.sh')

async function openDirector(page) {
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText(DIRECTOR_LABEL, { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 15_000 })
  await entry.click()
}

test('worker on the usage-limit menu shows the quota banner, not a permission banner', async ({ page }) => {
  await page.goto(`/agent/${WORKER}`, { waitUntil: 'domcontentloaded' })
  await expect(page.getByTestId('agent-usage-limit-banner')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('agent-usage-limit-banner')).toContainText('Claude usage limit reached')
  // Give a late permission banner time to appear before asserting it never did.
  await page.waitForTimeout(3_000)
  await expect(page.getByText('Tool permission')).toHaveCount(0)
})

test('worker on a genuine permission menu shows the Tool permission banner', async ({ page }) => {
  await page.goto(`/agent/${PERMISSION}`, { waitUntil: 'domcontentloaded' })
  await expect(page.getByText('Tool permission').first()).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('agent-usage-limit-banner')).toHaveCount(0)
})

test('director at the limit shows no permission banner and a disabled Continue', async ({ page }) => {
  await openDirector(page)
  await expect(page.getByTestId('director-usage-limit-banner')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByText('Tool permission')).toHaveCount(0)
  // Continue is also enabled before usage loads, so wait for the limited
  // usage to be applied before trusting a disabled button.
  await expect(page.getByTestId('director-usage-limit-continue')).toBeDisabled({ timeout: 15_000 })
})

test('director below the limit has Continue enabled and clicking it continues', async ({ page }) => {
  await openDirector(page)
  await expect(page.getByTestId('director-usage-limit-banner')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByText('Tool permission')).toHaveCount(0)
  const button = page.getByTestId('director-usage-limit-continue')
  await expect(button).toBeEnabled({ timeout: 15_000 })
  // Closing the page cancels an in-flight request, and with it the daemon's
  // delivery, so wait for the POST to finish.
  const sent = page.waitForResponse(
    r => r.url().includes('/messages') && r.request().method() === 'POST', { timeout: 30_000 })
  await button.click()
  expect((await sent).ok()).toBe(true)
})
