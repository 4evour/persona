// The Meetings page's online meetings (docs/web/web.md "Meetings", Online meetings), as evidence for a reviewer: the
// upcoming meetings by day, empty, with a series and a one-off booked and an overlap, the Book menu of a repeating
// meeting, the bookings list, the join card joining, waiting, in the meeting and failed (in the hub's words, with what
// the hub says to offer), the calendar grant and its wait as a link, a calendar that could not be read, and a pasted
// link the hub finds no meeting in; at phone (390 px) and desktop (1280 px) width, light and dark. Each moment sets the
// mock's mode first.
//
//   PORT=18761 MOCK_MEETINGS=1 python3 scripts/mock/mock_hub.py
//   (cd web && PERSONA_HUB_URL=http://127.0.0.1:18761 npx vite --host 127.0.0.1 --port 5174)
//   node web/e2e/meetings-join.mjs http://127.0.0.1:5174 http://127.0.0.1:18761 <out directory> [en|zh-Hans|ja] [only]
import { outDir, shoot } from "./capture/browser.mjs";

const [origin, hub, out, lang = "en", only = ""] = process.argv.slice(2);
if (!origin || !hub || !out) {
  console.log("usage: node web/e2e/meetings-join.mjs <web origin> <mock hub origin> <out directory> [en|zh-Hans|ja] [only]");
  process.exit(2);
}
outDir(out);

/** Sets the mock's mode (scripts/mock/meetings_mock.py) after a reset. */
async function mode(query) {
  for (const path of ["/mock/reset", `/mock/meetings?${query}`]) {
    const r = await fetch(`${hub}${path}`, { headers: { Authorization: "Bearer mock" } });
    if (!r.ok) throw new Error(`${path}: ${r.status} ${await r.text()}`);
  }
}

/** Nothing may open a tab: every outside page is a link. */
const setup = async (ctx) => {
  await ctx.addInitScript(() => {
    localStorage.setItem("persona.meetings.source", "mic");
    window.open = () => null;
  });
};

const section = '[data-testid="online-meetings"]';
/** The section in view at the top of the page's scroller, once its upcoming meetings settled. */
const settledUpcoming = async (page) => {
  await page.locator(section).waitFor({ timeout: 30000 });
  await page.locator('[data-testid="meetings-upcoming"]:not([data-state="loading"])').waitFor({ timeout: 30000 });
};
const toTop = async (page, sel = section) => {
  await page.locator(sel).first().evaluate((el) => el.scrollIntoView({ block: "start" }));
  await page.waitForTimeout(500);
};
const liveJoin = (phase) => async (page) => {
  await page.locator('[data-testid="meeting-row"][data-live="true"] [data-testid="meeting-row-join"]').first().click();
  await page.locator(`[data-testid="meeting-join"][data-phase="${phase}"]`).waitFor({ timeout: 30000 });
  await toTop(page);
};

const sizes = { desktop: { w: 1280, h: 900, lang }, phone: { w: 390, h: 844, lang } };
let ok = true;

async function moment(name, query, { ready = settledUpcoming, act = (page) => toTop(page), themes = ["light", "dark"] } = {}) {
  if (only && !name.startsWith(only)) return;
  for (const [width, size] of Object.entries(sizes)) {
    for (const theme of themes) {
      await mode(query);
      ok = (await shoot(origin, {
        name: `${name}-${width}-${lang}-${theme}`, out, path: "/meetings", theme,
        size: { ...size, setup },
        ready,
        act: async (page) => {
          await act(page);
          await page.waitForTimeout(400);
        },
      })) && ok;
    }
  }
}

await moment("a-empty", "calendar=empty");
await moment("b-list", "calendar=ready");
await moment("c-booked-series", "calendar=ready&bookings=overlap", {
  act: async (page) => {
    await page.locator('[data-testid="meeting-row"][data-booked="series"]').first().waitFor({ timeout: 30000 });
    await toTop(page);
  },
});
await moment("c-book-menu", "calendar=ready", {
  act: async (page) => {
    const book = page.locator('[data-testid="meeting-row"]:not([data-booked]) [data-testid="meeting-row-book"][aria-haspopup="menu"]').first();
    await book.scrollIntoViewIfNeeded();
    await book.click();
    await page.locator('[role="menu"]').waitFor({ timeout: 10000 });
  },
});
await moment("d-bookings", "calendar=ready&bookings=overlap", {
  act: async (page) => {
    await page.locator('[data-testid="meetings-tab-booked"]').click();
    await page.locator('[data-testid="booking-row"]').first().waitFor({ timeout: 30000 });
    await toTop(page);
  },
});
await moment("e-joining", "join=joined&delay=20", { act: liveJoin("joining") });
await moment("e-waiting", "join=waiting", { act: liveJoin("waiting") });
await moment("e-in-meeting", "join=joined", { act: liveJoin("joined") });
await moment("f-failed", "join=failed&reason=agents_not_allowed", { act: liveJoin("failed") });
await moment("f-failed-passcode", "join=passcode", { act: liveJoin("failed") });
await moment("g-needs-grant", "calendar=needs_grant&grant_after=600");
await moment("g-grant-pending", "calendar=grant_pending&grant_after=600", {
  act: async (page) => {
    await page.locator('a[data-testid="meetings-grant-open"]').waitFor({ timeout: 30000 });
    await toTop(page);
  },
});
await moment("h-load-failed", "calendar=failed");
await moment("h-paste-invalid", "calendar=ready", {
  act: async (page) => {
    await page.locator('[data-testid="meetings-input"]').fill("see you at the usual place");
    await page.locator('[data-testid="meetings-paste-go"]').click();
    await page.locator('[data-testid="meetings-paste"] [role="alert"]').waitFor({ timeout: 30000 });
    await toTop(page, '[data-testid="meetings-paste"]');
  },
});
await moment("h-paste-book", "calendar=ready", {
  act: async (page) => {
    await page.locator('[data-testid="meetings-input"]').fill("https://meetings.example.com/j/123456789");
    await page.locator('[data-testid="meetings-when"]').fill("2030-01-02T09:30");
    await toTop(page, '[data-testid="meetings-paste"]');
  },
});
console.log(ok ? "SHOOT: OK" : "SHOOT: FAIL");
process.exit(ok ? 0 : 1);
