const { test, expect } = require('@playwright/test');

const telegramIcon = 'img[src="/platform-telegram.svg"]';

async function expectPlatformButtonSizes(page) {
  const buttons = await page.locator('#wa-overlay .platform-action:visible').evaluateAll(elements =>
    elements.map(button => {
      const { width, height, left, right } = button.getBoundingClientRect();
      const row = button.parentElement.getBoundingClientRect();
      return { label: button.textContent.trim(), width, height, fits: left >= row.left && right <= row.right + 1 };
    })
  );
  expect(buttons.length).toBeGreaterThan(1);
  for (const { label, width, height, fits } of buttons) {
    expect(height, label).toBe(44);
    expect(width, label).toBeGreaterThanOrEqual(108);
    expect(fits, label).toBe(true);
  }
}

test('links Telegram through Platforms with QR and two-step verification', async ({ page }) => {
  let status = { state: 'unpaired', ready: true, connected: false, paired: false };
  const qrImage = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+gm8sAAAAASUVORK5CYII=';
  await page.route('**/api/status', async route => {
    const response = await route.fetch();
    const appStatus = await response.json();
    await route.fulfill({ response, json: { ...appStatus, telegram: status } });
  });
  await page.route('**/api/telegram/status', route => route.fulfill({ json: status }));
  await page.route('**/api/telegram/connect', async route => {
    expect(route.request().method()).toBe('POST');
    status = { ...status, state: 'pairing', has_qr: true, qr_expires_at_ms: Date.now() + 30_000 };
    await route.fulfill({ json: status });
  });
  await page.route('**/api/telegram/qr', route => route.fulfill({ json: { png_data_url: qrImage } }));
  await page.route('**/api/telegram/password', async route => {
    expect(route.request().postDataJSON()).toEqual({ password: 'local test password' });
    status = { state: 'online', ready: true, connected: true, paired: true };
    await route.fulfill({ json: status });
  });

  await page.goto('/');
  await page.keyboard.press('Control+,');
  const telegram = page.locator('#telegram-section');
  await expect(telegram).toBeVisible();
  await expect(telegram.locator(telegramIcon)).toHaveJSProperty('naturalWidth', 1000);
  await expectPlatformButtonSizes(page);
  await expect(telegram.getByLabel('Two-step verification password')).toBeHidden();
  await telegram.getByRole('button', { name: 'Connect Telegram' }).click();
  await expect(telegram.getByAltText('Telegram sign-in QR code')).toHaveAttribute('src', qrImage);

  status = { ...status, has_qr: false, password_required: true };
  const password = telegram.getByLabel('Two-step verification password');
  await expect(password).toBeVisible();
  await expect(telegram.getByAltText('Telegram sign-in QR code')).toBeHidden();
  await expectPlatformButtonSizes(page);
  await password.fill('local test password');
  await telegram.getByRole('button', { name: 'Verify password' }).click();
  await expect(telegram.locator('#telegram-status-pill')).toHaveText('Connected');
  await expect(password).toHaveValue('');
  await expect(telegram.getByRole('button', { name: 'Unlink Telegram' })).toBeVisible();
  await expectPlatformButtonSizes(page);
});

test('saves Telegram API credentials and offers linking in the legacy store', async ({ page }) => {
  let status = { state: 'unconfigured', ready: false, can_configure: true, credentials_configured: false };
  await page.route('**/api/status', async route => {
    const response = await route.fetch();
    const appStatus = await response.json();
    await route.fulfill({ response, json: { ...appStatus, v2_primary: false, telegram: status } });
  });
  await page.route('**/api/telegram/status', route => route.fulfill({ json: status }));
  await page.route('**/api/telegram/configure', async route => {
    expect(route.request().postDataJSON()).toEqual({ api_id: '12345', api_hash: 'example-client-hash' });
    status = { ...status, ready: true, state: 'unpaired', credentials_configured: true };
    await route.fulfill({ json: status });
  });
  await page.goto('/');
  await page.keyboard.press('Control+,');
  const telegram = page.locator('#telegram-section');
  await expect(telegram).toBeVisible();
  await expect(telegram.getByRole('button', { name: 'Connect Telegram', includeHidden: true })).toBeHidden();
  const apiID = telegram.getByLabel('API ID');
  const apiHash = telegram.getByLabel('API hash');
  const save = telegram.getByRole('button', { name: 'Save credentials' });
  const desktopID = await apiID.boundingBox();
  const desktopHash = await apiHash.boundingBox();
  const desktopSave = await save.boundingBox();
  expect(desktopID.height).toBeLessThan(50);
  expect(desktopID.x + desktopID.width).toBeLessThan(desktopHash.x);
  expect(desktopSave.y).toBeGreaterThan(desktopHash.y + desktopHash.height);
  await expectPlatformButtonSizes(page);

  await page.setViewportSize({ width: 390, height: 844 });
  await page.getByRole('button', { name: 'Back to conversations' }).click();
  await page.keyboard.press('Control+,');
  await expect(apiID).toBeVisible();
  await expect(apiHash).toBeVisible();
  const mobileID = await apiID.boundingBox();
  const mobileHash = await apiHash.boundingBox();
  expect(mobileHash.y).toBeGreaterThan(mobileID.y + mobileID.height);
  expect(mobileHash.x + mobileHash.width).toBeLessThan(390);
  await expectPlatformButtonSizes(page);

  await apiID.fill('12345');
  await apiHash.fill('example-client-hash');
  await save.click();
  await expect(telegram.locator('#telegram-status-pill')).toHaveText('Not linked');
  await expect(telegram.getByRole('button', { name: 'Connect Telegram' })).toBeVisible();
  await expect(apiHash).toHaveValue('');

  await page.setViewportSize({ width: 320, height: 844 });
  await expectPlatformButtonSizes(page);
  await telegram.getByRole('button', { name: 'Change API credentials' }).click();
  const cancel = telegram.getByRole('button', { name: 'Cancel', exact: true });
  await expect(cancel).toBeVisible();
  await expectPlatformButtonSizes(page);
  await cancel.click();
  await expect(telegram.getByRole('button', { name: 'Connect Telegram' })).toBeVisible();
});

test('shows the Telegram icon on conversation badges and route tabs', async ({ page }) => {
  const timestamp = Date.now();
  const direct = {
    ConversationID: 'telegram:user:801',
    Name: 'Telegram-only contact',
    Participants: JSON.stringify([{ name: 'Telegram-only contact', number: 'user:801' }]),
    LastMessageTS: timestamp,
    source_platform: 'telegram',
  };
  const linkedTelegram = {
    ...direct,
    ConversationID: 'telegram:user:802',
    Name: 'Multi-platform contact',
    Participants: JSON.stringify([{ name: 'Multi-platform contact', number: 'user:802' }]),
    LastMessageTS: timestamp - 1,
    unified_id: 'multi-platform-icon-test',
  };
  const linkedWhatsApp = {
    ...linkedTelegram,
    ConversationID: 'whatsapp:15555550102@s.whatsapp.net',
    Participants: JSON.stringify([{ name: 'Multi-platform contact', number: '+15555550102' }]),
    LastMessageTS: timestamp - 2,
    source_platform: 'whatsapp',
  };
  const group = {
    ConversationID: 'telegram:channel:801',
    Name: 'Telegram book club',
    IsGroup: true,
    Participants: JSON.stringify([{ number: 'user:101', is_me: true }]),
    LastMessageTS: timestamp - 3,
    source_platform: 'telegram',
  };
  await page.route('**/api/conversations?limit=200', async route => {
    const response = await route.fetch();
    const conversations = await response.json();
    await route.fulfill({ response, json: [direct, linkedTelegram, linkedWhatsApp, group, ...conversations] });
  });
  await page.goto('/');

  const filter = page.getByRole('button', { name: 'Telegram 3', exact: true });
  await expect(filter.locator(telegramIcon)).toHaveJSProperty('naturalWidth', 1000);
  await filter.click();
  const list = page.locator('#conversation-list');
  await list.getByText(group.Name, { exact: true }).click();
  await expect(page.locator('#chat-header-name')).toHaveText(group.Name);
  await expect(page.locator('#chat-header-name')).toBeDisabled();
  await expect(page.locator('#chat-header-status')).toHaveText('Group chat');
  const directThread = list.locator('.convo-item', { hasText: direct.Name });
  await expect(directThread.locator('.avatar-platform-stack').locator(telegramIcon)).toBeVisible();
  await directThread.click();

  const header = page.locator('#chat-header-source');
  await expect(header.locator('.platform-chip[title="Telegram"]').locator(telegramIcon)).toBeVisible();
  await list.getByText(linkedTelegram.Name, { exact: true }).click();
  await expect(header.getByRole('button', { name: 'Telegram', exact: true }).locator(telegramIcon)).toBeVisible();
  await expect(header.getByRole('button', { name: 'WhatsApp', exact: true }).locator('img[src="/platform-whatsapp.svg"]')).toBeVisible();
});
