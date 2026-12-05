#!/usr/bin/env node
'use strict';

// Retrieves one hospital's wait times through a real headless browser.
//
// The site sits behind a commercial bot manager that answers a plain HTTP client
// with a redirect into a JavaScript challenge. A browser clears that challenge by
// running the script, so we drive a persistent browser profile that keeps the
// resulting session cookie between hourly runs.
//
// Usage: browser.js <QEH|PCH>
//
// Prints an envelope on stdout:
//   {"ok":true,"status":200,"error":"","body":<workflow json>}
//   {"ok":false,"status":<code>,"error":"<reason>","body":null}
//
// Exits non-zero only when the browser itself cannot start.

const { chromium } = require('patchright');

const ENDPOINT =
  process.env.WORKFLOW_ENDPOINT || 'https://wdf.princeedwardisland.ca/api/workflow';
const PROFILE_DIR = process.env.PROFILE_DIR || '.chrome-profile';
const CHROME_BIN = process.env.CHROME_BIN || undefined;
const CHALLENGE_WAIT_MS = Number(process.env.CHALLENGE_WAIT_MS || 60000);
const RETRY_PAUSE_MS = 3000;

// The bundled browser reports itself as "HeadlessChrome", which the bot manager
// rejects on sight, so present a plain Chrome user agent. The version tracks the
// browser pinned by patchright; bump both together.
const CHROME_UA =
  process.env.CHROME_UA ||
  'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/156.0.0.0 Safari/537.36';

const PAGES = {
  QEH: 'https://www.princeedwardisland.ca/en/feature/emergency-department-wait-times-queen-elizabeth-hospital-qeh',
  PCH: 'https://www.princeedwardisland.ca/en/feature/emergency-department-wait-times-prince-county-hospital-pch',
};

function workflowPayload(location) {
  const name = `ERWaitTimes_${location}`;
  return {
    appName: name,
    featureName: name,
    metaVars: { service_id: null, save_location: null },
    queryVars: { service: name, activity: name },
    queryName: name,
  };
}

// looksLikeWorkflow reports whether the response is the site's table payload
// rather than a challenge page.
function looksLikeWorkflow(text) {
  if (typeof text !== 'string') return false;
  const trimmed = text.trim();
  if (!trimmed.startsWith('{')) return false;

  try {
    const parsed = JSON.parse(trimmed);
    return (
      Array.isArray(parsed.data) &&
      parsed.data.some((node) => node && node.type === 'TableV2')
    );
  } catch {
    return false;
  }
}

async function requestWaitTimes(page, location) {
  const body = JSON.stringify(workflowPayload(location));

  try {
    return await page.evaluate(
      async ({ endpoint, payload }) => {
        const res = await fetch(endpoint, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: payload,
          credentials: 'include',
        });
        return { status: res.status, text: await res.text() };
      },
      { endpoint: ENDPOINT, payload: body },
    );
  } catch (err) {
    // While the challenge page is showing, the request to the api origin fails
    // outright. Treat that as "not ready yet" and let the caller retry.
    return { status: 0, text: '', error: err.message };
  }
}

// waitForWaitTimes keeps asking for the payload while the challenge clears. The
// browser has already loaded the page, so each retry is a plain fetch that picks
// up the session cookie once it exists.
async function waitForWaitTimes(page, location) {
  const deadline = Date.now() + CHALLENGE_WAIT_MS;
  let last = { status: 0, text: '' };

  while (Date.now() < deadline) {
    last = await requestWaitTimes(page, location);
    if (last.status === 200 && looksLikeWorkflow(last.text)) {
      return { ok: true, result: last };
    }
    await page.waitForTimeout(RETRY_PAUSE_MS);
  }

  return { ok: false, result: last };
}

async function main() {
  const location = process.argv[2];
  if (!PAGES[location]) {
    throw new Error(`usage: browser.js <${Object.keys(PAGES).join('|')}>`);
  }

  const context = await chromium.launchPersistentContext(PROFILE_DIR, {
    headless: true,
    executablePath: CHROME_BIN,
    userAgent: CHROME_UA,
    locale: 'en-CA',
    timezoneId: 'America/Halifax',
    viewport: { width: 1440, height: 900 },
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
  });

  try {
    const page = context.pages()[0] || (await context.newPage());
    await page.goto(PAGES[location], { waitUntil: 'domcontentloaded', timeout: 60000 });

    const attempt = await waitForWaitTimes(page, location);

    if (attempt.ok) {
      process.stdout.write(
        `{"ok":true,"status":200,"error":"","body":${attempt.result.text.trim()}}\n`,
      );
      return;
    }

    let reason;
    if (attempt.result.status === 0) {
      reason = `the site could not be reached: ${attempt.result.error || 'unknown error'}`;
    } else if (attempt.result.status === 200) {
      reason = 'the site returned no wait-time table';
    } else {
      reason = `the site answered with status ${attempt.result.status}`;
    }
    process.stdout.write(
      `{"ok":false,"status":${attempt.result.status},"error":${JSON.stringify(reason)},"body":null}\n`,
    );
  } finally {
    await context.close();
  }
}

main().catch((err) => {
  process.stderr.write(`${err && err.stack ? err.stack : err}\n`);
  process.exit(1);
});
