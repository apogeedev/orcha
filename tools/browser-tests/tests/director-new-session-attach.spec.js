// New session landing composer and in-session composer attachment e2e test
// (bd orcha-adaqkq originally; extended by bd orcha-3nfzg6 for orcha-kgxjde /
// orcha-mbq3kk, which widened attachments from images-only to any UTF-8
// plain-text file, preserved real filenames end to end, and gave the
// in-session composer (DirectorSessionView) the same attach affordance the
// landing composer (PromptBox) always had).
//
// Drives the browser-side behaviour that only a real page can exercise: the
// hidden file input wired to the attach icon on both composers, the drag/drop
// handler on each composer, Ctrl/Cmd-V clipboard paste, and the fact that the
// server-side upload directory path (internal/directorsess/uploads.go,
// `.orcha/director_uploads/...`) never leaks into the rendered transcript
// (web_ui/dashboard/conversation/viewer.js ATTACHMENT_MARKER_RE /
// stripImageAttachmentMarkers).
//
// No data-testid hooks exist for either composer's attach button, drop zone,
// or pending-attachment chips (checked against app.jsx as of this spec's
// authoring — orcha-3nfzg6). This spec falls back to selectors that are
// already semantically stable:
//   - the attach button: title="Attach file" (clicked directly; the
//     resulting native file chooser is driven via page.waitForEvent('filechooser')).
//     Both composers use this same title, but the landing composer (PromptBox)
//     and the in-session composer (DirectorSessionView) are never mounted at
//     the same time — submitting the landing composer replaces it with the
//     session view — so the title is unambiguous within a given page state.
//   - the hidden file input: input[type="file"] (used directly for the
//     drag/drop/paste/removal tests, which are not exercising the button)
//   - the drop zone: each composer's root <div> — the immediate parent
//     of that composer's hidden file input, which is where app.jsx wires
//     onDragOver/onDrop
//   - a pending attachment chip: a <span> that contains a
//     title="Remove attachment" button (unique to the composer; the
//     post-send transcript chip has no remove button). Its text is the
//     real filename once uploaded ("uploading…" while pending) — never the
//     literal "<image>", even for image attachments.
//   - the send button: title="send" (landing composer) or
//     data-testid="director-send" (in-session composer)
//   - the transcript chip once sent: .cv-attachments__chip (viewer.js),
//     labelled with the attachment's real (sanitized) filename
//
// Prereq: the bash harness (tests/director_new_session_attach_e2e.sh) has
// already started an isolated orcha daemon at ORCHA_WEB_URL with a
// claude-director agent config available. This spec does not start the
// server; each test that needs a session drives the real "New session" flow
// through the UI (or, for in-session composer coverage, sends one message via
// the landing composer first to open a session).

const path = require('node:path');
const fs = require('node:fs');
const { test, expect } = require('@playwright/test');

const FIXTURE_IMAGE = path.join(__dirname, '..', 'fixtures', 'test-image.png');
const FIXTURE_MARKDOWN = path.join(__dirname, '..', 'fixtures', 'attachment-plan.md');
const FIXTURE_REJECTED_BINARY = path.join(__dirname, '..', 'fixtures', 'rejected-binary.pdf');
const UPLOAD_DIR_MARKER = '.orcha/director_uploads';
// Matches a leaked absolute-ish path ending in either an image or a plain
// text/document extension — the widened accept list now covers both, so the
// path-leak regression this spec exists to catch must too.
const LEAKED_PATH_RE = /\/[A-Za-z0-9_.\-]+\/[A-Za-z0-9_.\-/]+\.(png|jpg|jpeg|gif|webp|md|markdown|txt|json|csv|log|yaml|yml|pdf)/i;

test.describe.serial('Director composer attachments', () => {
  test.beforeAll(() => {
    for (const f of [FIXTURE_IMAGE, FIXTURE_MARKDOWN, FIXTURE_REJECTED_BINARY]) {
      if (!fs.existsSync(f)) {
        throw new Error(`fixture missing: ${f}`);
      }
    }
  });

  // Navigate to the "New session" landing composer via the sidebar.
  async function openNewSession(page) {
    await page.goto('/');
    // The sidebar's "New session" row mixes a "＋" glyph and the label text
    // as bare sibling text nodes, so there is no element whose own text is
    // exactly "New session" to target. The adjacent "+" next to the
    // "Director" section heading is a dedicated title="New director session"
    // element with the same onNav('director') handler.
    await page.getByTitle('New director session').click();
    await expect(page.getByTitle('Attach file')).toBeVisible({ timeout: 15_000 });
  }

  // A pending (not-yet-sent) attachment chip in a composer: the only <span>
  // containing a "Remove attachment" button. Distinct from the post-send
  // transcript chip (.cv-attachments__chip), which has no button.
  function pendingChips(page) {
    return page.locator('span:has(button[title="Remove attachment"])');
  }

  function landingSendButton(page) {
    return page.getByTitle('send');
  }

  function sessionSendButton(page) {
    return page.getByTestId('director-send');
  }

  // Each composer's onDragOver/onDrop handlers live on its root <div>. The
  // hidden file input is a direct child of that root div (no wrapper in
  // between), so its immediate parent is a stable way to reach the drop
  // target without hardcoding an ancestor depth through the header, chip
  // list, and footer. `nth` selects which composer's input/root to use when
  // more than one could exist on the page (there is normally only one).
  function dropZone(page, nth = 0) {
    return page.locator('input[type="file"]').nth(nth).locator('xpath=..');
  }

  async function dispatchDropWithFixture(target, fixturePath, fileName, mimeType) {
    const b64 = fs.readFileSync(fixturePath).toString('base64');
    await target.dispatchEvent('drop', {
      dataTransfer: await target.page().evaluateHandle(({ base64, name, type }) => {
        const bytes = Uint8Array.from(atob(base64), c => c.charCodeAt(0));
        const file = new File([bytes], name, { type });
        const dt = new DataTransfer();
        dt.items.add(file);
        return dt;
      }, { base64: b64, name: fileName, type: mimeType }),
    });
  }

  test('choosing an image via the attach button adds a chip labelled with the real filename', async ({ page }) => {
    await openNewSession(page);

    // Drive the actual button click so a regression in the attach button's
    // onClick/file-picker wiring would fail this test, not just a regression
    // in the hidden input's change handler.
    const fileChooserPromise = page.waitForEvent('filechooser');
    await page.getByTitle('Attach file').click();
    const fileChooser = await fileChooserPromise;
    await fileChooser.setFiles(FIXTURE_IMAGE);

    const chip = pendingChips(page).first();
    await expect(chip).toBeVisible({ timeout: 10_000 });
    // Uploads resolve fast against a local daemon; chip settles from
    // "uploading…" to the real filename once the server assigns an id. The
    // chip must never show the literal "<image>" placeholder — that was the
    // pre-orcha-mbq3kk behaviour this test now guards against regressing to.
    await expect(chip).toContainText('test-image.png', { timeout: 10_000 });
    await expect(chip).not.toContainText('<image>');

    await chip.getByTitle('Remove attachment').click();
    await expect(pendingChips(page)).toHaveCount(0);
  });

  test('dropping an image file onto the landing composer adds a chip labelled with the real filename', async ({ page }) => {
    await openNewSession(page);

    await dispatchDropWithFixture(dropZone(page), FIXTURE_IMAGE, 'dropped-image.png', 'image/png');

    const chip = pendingChips(page).first();
    await expect(chip).toBeVisible({ timeout: 10_000 });
    await expect(chip).toContainText('dropped-image.png', { timeout: 10_000 });

    await chip.getByTitle('Remove attachment').click();
    await expect(pendingChips(page)).toHaveCount(0);
  });

  test('pasting an image adds a chip; pasting plain text inserts text and adds no chip', async ({ page }) => {
    await openNewSession(page);
    const textarea = page.locator('textarea[placeholder="what should the director work on?"]');

    // Plain text paste: default behaviour is left alone, so this must insert
    // text into the composer and must not create any attachment chip. A
    // script-dispatched ClipboardEvent is not trusted, so browsers never run
    // its native default action (text insertion) even when nothing calls
    // preventDefault() — only a real OS-level paste does. Route through the
    // real clipboard and a real keyboard shortcut so the browser's default
    // action actually fires, which is the only way to observe that the app's
    // handlePaste truly leaves plain-text paste alone.
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write']);
    await page.evaluate(() => navigator.clipboard.writeText('pasted plain text'));
    await textarea.click();
    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+V' : 'Control+V');
    await expect(textarea).toHaveValue('pasted plain text', { timeout: 10_000 });
    await expect(pendingChips(page)).toHaveCount(0);

    // Image paste: uploaded and the default paste is suppressed.
    const b64 = fs.readFileSync(FIXTURE_IMAGE).toString('base64');
    await textarea.evaluate((el, base64) => {
      const bytes = Uint8Array.from(atob(base64), c => c.charCodeAt(0));
      const file = new File([bytes], 'pasted-image.png', { type: 'image/png' });
      const dt = new DataTransfer();
      dt.items.add(file);
      el.dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true }));
    }, b64);

    const chip = pendingChips(page).first();
    await expect(chip).toBeVisible({ timeout: 10_000 });
    await expect(chip).toContainText('pasted-image.png', { timeout: 10_000 });
    // The image paste must not have altered previously-inserted text.
    await expect(textarea).toHaveValue('pasted plain text');

    await chip.getByTitle('Remove attachment').click();
    await expect(pendingChips(page)).toHaveCount(0);
  });

  test('removing a chip before send clears it and re-disables the send button', async ({ page }) => {
    await openNewSession(page);

    await expect(landingSendButton(page)).toBeDisabled();

    const fileInput = page.locator('input[type="file"]');
    await fileInput.setInputFiles(FIXTURE_IMAGE);

    const chip = pendingChips(page).first();
    await expect(chip).toContainText('test-image.png', { timeout: 10_000 });
    await expect(landingSendButton(page)).toBeEnabled();

    await chip.getByTitle('Remove attachment').click();

    await expect(pendingChips(page)).toHaveCount(0);
    await expect(landingSendButton(page)).toBeDisabled();
  });

  test('attaching a genuinely unsupported binary file leaves no chip', async ({ page }) => {
    await openNewSession(page);

    const fileInput = page.locator('input[type="file"]');
    await fileInput.setInputFiles(FIXTURE_REJECTED_BINARY);

    // The upload starts as a pending "uploading…" chip, then the server
    // sniffs the bytes, returns 415, and useAttachments' catch path removes
    // it — never settling into an uploaded chip with an id.
    await page.waitForTimeout(2_000);
    await expect(pendingChips(page)).toHaveCount(0);
    await expect(landingSendButton(page)).toBeDisabled();
  });

  test('sending a markdown attachment opens the session, shows a transcript chip labelled with the real filename, and never leaks the upload path', async ({ page }) => {
    test.setTimeout(120_000);

    await openNewSession(page);

    const fileInput = page.locator('input[type="file"]');
    await fileInput.setInputFiles(FIXTURE_MARKDOWN);

    const chip = pendingChips(page).first();
    await expect(chip).toContainText('attachment-plan.md', { timeout: 10_000 });

    const marker = `e2e-new-session-attach-md-${Date.now()}`;
    await page.locator('textarea[placeholder="what should the director work on?"]').fill(marker);

    await landingSendButton(page).click();

    // Submitting opens the session: the landing composer is replaced by the
    // in-session view, identified by its distinct placeholder text.
    const sessionInput = page.locator('textarea[placeholder="Message director…"]');
    await expect(sessionInput).toBeVisible({ timeout: 20_000 });

    const transcript = page.locator('.cv-shell');
    await expect(transcript.getByText(marker)).toBeVisible({ timeout: 60_000 });

    // The first transcript message must render an attachment chip labelled
    // with the real filename, not "<image>" (which would be wrong even for
    // an image attachment now, and was never correct for a text file).
    const transcriptChip = transcript.locator('.cv-attachments__chip').first();
    await expect(transcriptChip).toBeVisible({ timeout: 15_000 });
    await expect(transcriptChip).toHaveText('attachment-plan.md');

    // The one assertion this spec exists to protect: the rendered transcript
    // text must never contain the server-side upload directory path, nor any
    // absolute filesystem path — for a text attachment extension as well as
    // an image one.
    const transcriptText = await transcript.innerText();
    expect(transcriptText).not.toContain(UPLOAD_DIR_MARKER);
    expect(transcriptText).not.toMatch(LEAKED_PATH_RE);
  });

  test('attaching and sending a file from the in-session composer of an already-open session shows the message and its chip', async ({ page }) => {
    test.setTimeout(120_000);

    // Open a session first via a plain text message on the landing composer,
    // then exercise the in-session composer's own attach affordance.
    await openNewSession(page);
    const openMarker = `e2e-open-session-${Date.now()}`;
    await page.locator('textarea[placeholder="what should the director work on?"]').fill(openMarker);
    await landingSendButton(page).click();

    const sessionInput = page.locator('textarea[placeholder="Message director…"]');
    await expect(sessionInput).toBeVisible({ timeout: 20_000 });
    const transcript = page.locator('.cv-shell');
    await expect(transcript.getByText(openMarker)).toBeVisible({ timeout: 60_000 });

    // The in-session composer must now expose the same attach affordance the
    // landing composer has always had.
    await expect(page.getByTitle('Attach file')).toBeVisible();

    const fileChooserPromise = page.waitForEvent('filechooser');
    await page.getByTitle('Attach file').click();
    const fileChooser = await fileChooserPromise;
    await fileChooser.setFiles(FIXTURE_MARKDOWN);

    const chip = pendingChips(page).first();
    await expect(chip).toContainText('attachment-plan.md', { timeout: 10_000 });

    const sendMarker = `e2e-in-session-attach-${Date.now()}`;
    await sessionInput.fill(sendMarker);
    await expect(sessionSendButton(page)).toBeEnabled();
    await sessionSendButton(page).click();

    await expect(transcript.getByText(sendMarker)).toBeVisible({ timeout: 60_000 });
    await expect(transcript.locator('.cv-attachments__chip')).toHaveCount(1);
    await expect(transcript.locator('.cv-attachments__chip').first()).toHaveText('attachment-plan.md');

    const transcriptText = await transcript.innerText();
    expect(transcriptText).not.toContain(UPLOAD_DIR_MARKER);
    expect(transcriptText).not.toMatch(LEAKED_PATH_RE);
  });
});
