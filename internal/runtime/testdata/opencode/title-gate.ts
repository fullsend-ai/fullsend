// Test-only gate for the init-failure probe. It loads from the global config
// directory, so its hooks run before the adapter's. The main loop's message
// transform waits until the background title request has reached request
// preparation, then briefly for the provider, so a title request that
// bypasses lockdown is always observed.
import { existsSync, readFileSync, writeFileSync } from "node:fs";

const gate = process.env.FULLSEND_PROBE_GATE;
if (!gate) throw new Error("FULLSEND_PROBE_GATE is not set");
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const waitFor = async (ready, ms) => {
  for (const end = Date.now() + ms; Date.now() < end;) {
    if (ready()) return true;
    await sleep(20);
  }
  return ready();
};
const titleReached = () => existsSync(`${gate}.prepare`) && readFileSync(`${gate}.prepare`, "utf8") === "title";

export default async () => ({
  "experimental.chat.system.transform": async (_input, output) => {
    // OpenCode's title agent prompt identifies the background title request.
    const title = output.system.some((part) => part.includes("You are a title generator"));
    if (title || !existsSync(`${gate}.prepare`)) writeFileSync(`${gate}.prepare`, title ? "title" : "other");
  },
  "experimental.chat.messages.transform": async () => {
    const held = await waitFor(titleReached, 3000);
    if (held) await waitFor(() => existsSync(`${gate}.request`), 250);
    writeFileSync(`${gate}.held`, held ? "held-until-prepare" : "timed-out");
  },
});
