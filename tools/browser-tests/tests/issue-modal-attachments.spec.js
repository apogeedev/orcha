// Card image attachment + lightbox e2e test (bdd orcha-244nc3, covering the
// display feature added by orcha-4lygdp).
//
// Drives the browser-side behaviour that only a real page can exercise:
// image thumbnails rendered above the description, a non-image attachment
// rendered as a download chip, click-to-zoom into a lightbox that resolves
// the correct attachment by uuid, and — the highest-value assertion here —
// the Escape-key sequence. IssueModal already installs a document-level
// Escape handler that closes the card modal; the lightbox (ImageLightbox)
// stacks another document-level Escape handler on top of it. A regression
// there would make the first Escape close both the lightbox AND the card
// modal, which nothing else in the suite would catch.
//
// Prereq: the bash harness (tests/issue_modal_attachments_e2e.sh) has
// already started an isolated orcha daemon at ORCHA_WEB_URL, with:
//   - TEST_CARD_ID / TEST_CARD_TITLE: a card carrying two distinct image
//     attachments (in that order) and one non-image (.txt) attachment.
//   - TEST_EMPTY_CARD_ID / TEST_EMPTY_CARD_TITLE: a card with no
//     attachments at all, to guard against the "Attachments" heading
//     rendering on an empty section.
// This spec does not start the server or seed any cards itself.

const { test, expect } = require('@playwright/test');

const CARD_ID = process.env.TEST_CARD_ID || '';
const CARD_TITLE = process.env.TEST_CARD_TITLE || '';
const EMPTY_CARD_ID = process.env.TEST_EMPTY_CARD_ID || '';
const EMPTY_CARD_TITLE = process.env.TEST_EMPTY_CARD_TITLE || '';

test.beforeAll(() => {
  if (!CARD_ID) throw new Error('TEST_CARD_ID env var is not set');
  if (!CARD_TITLE) throw new Error('TEST_CARD_TITLE env var is not set');
  if (!EMPTY_CARD_ID) throw new Error('TEST_EMPTY_CARD_ID env var is not set');
  if (!EMPTY_CARD_TITLE) throw new Error('TEST_EMPTY_CARD_TITLE env var is not set');
});

// Open a card's modal from the dashboard by clicking its kanban title.
async function openCard(page, title) {
  await page.goto('/', { waitUntil: 'networkidle' });
  await page.getByText(title, { exact: true }).click();
  await expect(page.getByTestId('issue-modal')).toBeVisible({ timeout: 15_000 });
}

// The ImageLightbox root: the only <div> with both a direct <img> child and
// a direct close <button title="close"> child. IssueModal's own close
// button also carries title="close", so this scoping is what keeps the two
// from colliding once the lightbox is open.
function lightboxRoot(page) {
  return page.locator('div:has(> img):has(> button[title="close"])');
}

test.describe('card modal image attachments and lightbox', () => {
  test('thumbnails, non-image chip, and attachments-before-description ordering', async ({ page, request }) => {
    const detailResp = await request.get(`/api/issue/${CARD_ID}`);
    expect(detailResp.ok()).toBeTruthy();
    const detail = await detailResp.json();
    const attachments = detail.attachments || [];
    expect(attachments.length, 'seeded card should carry 3 attachments').toBe(3);
    const [imgA, imgB, txt] = attachments;

    await openCard(page, CARD_TITLE);
    const modal = page.getByTestId('issue-modal');

    // Two image thumbnails, scoped to the modal panel (excludes the lightbox,
    // which is not a descendant of [data-testid="issue-modal"]).
    const thumbnails = modal.locator('img');
    await expect(thumbnails).toHaveCount(2);

    // The non-image attachment renders as a download chip (an <a> with the
    // filename), never as an <img>.
    const chip = modal.locator('a', { hasText: txt.filename });
    await expect(chip).toBeVisible();
    await expect(chip.locator('img')).toHaveCount(0);

    // Both image thumbnails are present, identified by their uuids.
    await expect(modal.locator(`img[src$="/api/attachment/${imgA.uuid}"]`)).toBeVisible();
    await expect(modal.locator(`img[src$="/api/attachment/${imgB.uuid}"]`)).toBeVisible();

    // Attachments section appears BEFORE Description in DOM order.
    const order = await modal.evaluate(() => {
      const divs = Array.from(document.querySelectorAll('[data-testid="issue-modal"] div'));
      const isLabel = (el, text) => el.children.length === 0 && el.textContent.trim() === text;
      const attachmentsHeading = divs.find(el => isLabel(el, 'Attachments'));
      const descriptionHeading = divs.find(el => isLabel(el, 'Description'));
      if (!attachmentsHeading || !descriptionHeading) return 'missing';
      const rel = attachmentsHeading.compareDocumentPosition(descriptionHeading);
      return (rel & Node.DOCUMENT_POSITION_FOLLOWING) ? 'attachments-first' : 'description-first';
    });
    expect(order).toBe('attachments-first');
  });

  test('clicking the second thumbnail opens a lightbox showing that image, verified by uuid', async ({ page, request }) => {
    const detailResp = await request.get(`/api/issue/${CARD_ID}`);
    const detail = await detailResp.json();
    const [, imgB] = detail.attachments;

    await openCard(page, CARD_TITLE);
    const modal = page.getByTestId('issue-modal');
    const thumbnails = modal.locator('img');
    await expect(thumbnails).toHaveCount(2);

    await thumbnails.nth(1).click();

    const lb = lightboxRoot(page);
    await expect(lb).toBeVisible();
    const lbImg = lb.locator('img');
    await expect(lbImg).toHaveAttribute(
      'src',
      new RegExp(`/api/attachment/${imgB.uuid}$`)
    );
  });

  test('Escape closes the lightbox first, then the card modal on a second press', async ({ page }) => {
    await openCard(page, CARD_TITLE);
    const modal = page.getByTestId('issue-modal');
    const thumbnails = modal.locator('img');
    await thumbnails.nth(1).click();

    const lb = lightboxRoot(page);
    await expect(lb).toBeVisible();

    // First Escape: dismiss the lightbox only. The card modal must remain.
    await page.keyboard.press('Escape');
    await expect(lb).not.toBeVisible();
    await expect(modal).toBeVisible();

    // Second Escape: now closes the card modal.
    await page.keyboard.press('Escape');
    await expect(modal).not.toBeVisible();
  });

  test('the lightbox close "X" control closes only the lightbox', async ({ page }) => {
    await openCard(page, CARD_TITLE);
    const modal = page.getByTestId('issue-modal');
    const thumbnails = modal.locator('img');
    await thumbnails.nth(1).click();

    const lb = lightboxRoot(page);
    await expect(lb).toBeVisible();

    await lb.locator('button[title="close"]').click();

    await expect(lb).not.toBeVisible();
    await expect(modal).toBeVisible();
  });

  test('a card with no attachments shows no Attachments heading', async ({ page }) => {
    await openCard(page, EMPTY_CARD_TITLE);
    const modal = page.getByTestId('issue-modal');
    await expect(modal.getByText('Attachments', { exact: true })).not.toBeAttached();
    await expect(modal.locator('img')).toHaveCount(0);
  });
});
