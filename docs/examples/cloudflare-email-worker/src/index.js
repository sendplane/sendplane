// Cloudflare Email Worker: forwards sendplane probe mail to the inbound webhook
// (POST /probe/inbound/sendplane, ADR-0016). No dependencies, so it can also be
// pasted into the dashboard editor. Setup: docs/cloudflare.md.
//
// Configuration:
//   SENDPLANE_WEBHOOK_URL     var     https://<control>/probe/inbound/sendplane
//   SENDPLANE_WEBHOOK_SECRET  secret  one of probe.webhooks[].secrets

const PROBE_HEADER = "x-sendplane-probe";

// Only the header block is read. Anything longer than this is not a probe.
const MAX_HEADER_BYTES = 256 * 1024;

// Waits between delivery attempts inside one invocation.
const RETRY_DELAYS_MS = [1000, 4000];
const REQUEST_TIMEOUT_MS = 10_000;

export default {
  async email(message, env) {
    if (!env.SENDPLANE_WEBHOOK_URL || !env.SENDPLANE_WEBHOOK_SECRET) {
      // Throwing is a temporary SMTP failure: the mail is retried by its sender
      // and arrives once the Worker is configured.
      throw new Error("SENDPLANE_WEBHOOK_URL and SENDPLANE_WEBHOOK_SECRET are required");
    }

    // message.headers joins repeated fields into one string, which loses where
    // the first Authentication-Results (the one Cloudflare wrote) ends and the
    // order of the Received chain. The verdict depends on both, so the header
    // block is parsed from the raw message.
    const headers = parseHeaders(await readHeaderBlock(message.raw));
    if (!headers[PROBE_HEADER]) {
      // Other people's mail is none of sendplane's business: do not send it out.
      console.log("ignored: not a sendplane probe");
      return;
    }

    const body = JSON.stringify({ from: message.from, to: [message.to], headers });
    await deliver(env, body);
  },
};

async function deliver(env, body) {
  let failure = "";
  for (let attempt = 0; attempt <= RETRY_DELAYS_MS.length; attempt++) {
    if (attempt > 0) await sleep(RETRY_DELAYS_MS[attempt - 1]);

    let res;
    try {
      res = await fetch(env.SENDPLANE_WEBHOOK_URL, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          // Signed per attempt: the timestamp is what limits replay.
          "X-Sendplane-Signature": await sign(env.SENDPLANE_WEBHOOK_SECRET, body),
        },
        body,
        redirect: "manual",
        signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
      });
    } catch (err) {
      failure = String(err);
      continue;
    }

    const text = (await res.text()).trim().slice(0, 200);
    if (res.ok) {
      console.log(`delivered: ${res.status} ${text}`);
      return;
    }
    failure = `${res.status} ${text}`;
    if (res.status === 400 || res.status === 413) {
      // The same bytes can never succeed. Accept the mail and log, instead of
      // setReject(): a hard bounce would put the probe address on the sending
      // provider's suppression list and break every later probe.
      console.error(`dropped: ${failure}`);
      return;
    }
    // 401 (secret mismatch), 404, 429 and 5xx can be fixed or pass by themselves.
  }
  // A thrown error becomes a temporary (4xx) SMTP failure, so the sending
  // server keeps the mail and retries.
  throw new Error(`sendplane webhook failed: ${failure}`);
}

// X-Sendplane-Signature: t=<unix>,v1=hex(HMAC-SHA256(secret, "<t>.<body>"))
async function sign(secret, body) {
  const enc = new TextEncoder();
  const t = Math.floor(Date.now() / 1000);
  const key = await crypto.subtle.importKey(
    "raw",
    enc.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const mac = await crypto.subtle.sign("HMAC", key, enc.encode(`${t}.${body}`));
  const hex = [...new Uint8Array(mac)].map((b) => b.toString(16).padStart(2, "0")).join("");
  return `t=${t},v1=${hex}`;
}

// Reads the stream up to the empty line that ends the header block, and drops
// the rest of the message without buffering it.
async function readHeaderBlock(stream) {
  const reader = stream.getReader();
  const decoder = new TextDecoder();
  let text = "";
  let size = 0;
  try {
    while (size < MAX_HEADER_BYTES) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.byteLength;
      text += decoder.decode(value, { stream: true });
      const end = text.search(/\r?\n\r?\n/);
      if (end >= 0) return text.slice(0, end);
    }
  } finally {
    await reader.cancel().catch(() => {});
  }
  return text;
}

// { "lowercased-name": ["topmost value", "next value", ...] }, unfolded.
export function parseHeaders(block) {
  const headers = Object.create(null);
  let current = null;
  for (const line of block.split(/\r?\n/)) {
    if (/^[ \t]/.test(line)) {
      if (current) current[current.length - 1] += ` ${line.trim()}`;
      continue;
    }
    const colon = line.indexOf(":");
    if (colon <= 0) {
      current = null;
      continue;
    }
    const name = line.slice(0, colon).trim().toLowerCase();
    current = headers[name] ??= [];
    current.push(line.slice(colon + 1).trim());
  }
  return headers;
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}
