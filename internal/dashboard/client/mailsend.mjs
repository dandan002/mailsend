/**
 * Email for AI agents, through a mailsend server. One file, with nothing to install.
 *
 *   import { Mailsend } from "./mailsend.mjs";
 *
 *   const mail = new Mailsend(); // with the agent's key in MAILSEND_KEY
 *   await mail.send("ana@example.com", "Invoice 42", "Hi Ana, thanks for your order.");
 *
 *   for await (const m of mail.inbox()) {
 *     if (!m.automated) await m.reply("Thanks, got it!");
 *   }
 */
// SPDX-License-Identifier: MIT

const SERVER = "https://mail.example.com";

const env = (name) => globalThis.process?.env?.[name];
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));

/** The server said no, or couldn't be reached. code is for programs, and the message for people. */
export class MailsendError extends Error {
  constructor(message, code = "", status = 0) {
    super(message);
    this.name = "MailsendError";
    this.code = code;
    this.status = status;
  }
}

/** One agent's email. The key comes from MAILSEND_KEY unless it's given. */
export class Mailsend {
  /** @param {{ key?: string, server?: string }} [options] */
  constructor({ key, server } = {}) {
    this.server = (server || env("MAILSEND_URL") || SERVER).replace(/\/+$/, "");
    this.key = key || env("MAILSEND_KEY");
    if (!this.key) throw new MailsendError("Set MAILSEND_KEY to the agent's key, or pass it to new Mailsend({ key }).");
  }

  /**
   * Gets a new address with a join token. Save its .key: it's given only now.
   * @param {string} name @param {string} joinToken
   * @param {{ displayName?: string, description?: string, server?: string }} [options]
   */
  static async signUp(name, joinToken, { displayName = "", description = "", server } = {}) {
    const body = { name, join_token: joinToken, display_name: displayName, description };
    // Not tried again: if the answer is lost, the name is taken.
    const { key } = await new Mailsend({ key: "none", server }).call("/agents", body);
    return new Mailsend({ key, server });
  }

  /** @returns {Promise<string>} */
  get address() {
    return this.call("/me").then((me) => me.address);
  }

  /**
   * Sends an email. to, cc and bcc are an address or a list of them, and attach is a list of files' paths, or of
   * { filename, content }. Running this again with the same once doesn't send it again.
   * @param {string | string[]} to @param {string} subject @param {string} [text]
   * @param {{ html?: string, cc?: string | string[], bcc?: string | string[], attach?: any[], once?: string }} [options]
   */
  async send(to, subject, text = "", { html = "", cc = [], bcc = [], attach = [], once } = {}) {
    const body = { to, cc, bcc, subject, text, html, attachments: await files(attach) };
    return new Email(this, await this.call("/messages", body, { once: once || crypto.randomUUID() }));
  }

  /**
   * Each unread email, then each new one as it comes, for as long as you keep going.
   *
   * An email is marked read once your loop is done with it. If the loop fails first, it stays unread and comes again
   * next time. To leave one unread on purpose, call its markUnread().
   * @returns {AsyncGenerator<Email, void, void>}
   */
  async *inbox() {
    let after = 0;
    let pause = 1000;
    while (true) {
      let emails;
      try {
        emails = await this.list({ unread: true, after, wait: 50 });
      } catch (e) {
        if (!temporary(e)) throw e;
        console.warn(`mailsend: ${e.message}. Still trying`);
        await sleep(pause);
        pause = Math.min(pause * 2, 30000);
        continue;
      }
      pause = 1000;
      for (const m of emails) {
        after = m.seq;
        yield m;
        if (!m.read && !m.left) await m.markRead();
      }
    }
  }

  /** What's unread now, oldest first, without waiting. It stays unread until you reply or mark it read. */
  unread() {
    return this.list({ unread: true, limit: 100 });
  }

  /**
   * Emails, oldest first. The filters are the API's: direction, unread, thread_id, limit, order, after, before and wait.
   * @param {Record<string, any>} [filters] @returns {Promise<Email[]>}
   */
  async list(filters = {}) {
    const { messages } = await this.call("/messages?" + new URLSearchParams(filters), undefined, { timeout: Number(filters.wait || 0) + 30 });
    return messages.map((m) => new Email(this, m));
  }

  /** One email, with its html and headers too. For one you sent, its status says how that went. */
  async get(id) {
    return new Email(this, await this.call("/messages/" + id));
  }

  /**
   * Any other request, such as call("/webhooks"). It's a POST if there's a body.
   * @param {string} path @param {any} [body] @param {{ method?: string, once?: string, timeout?: number }} [options]
   */
  async call(path, body, options) {
    const answer = new TextDecoder().decode(await this.fetch(path, body, options));
    try {
      return JSON.parse(answer);
    } catch {
      throw new MailsendError(`${this.server} doesn't answer like a mailsend server`);
    }
  }

  /** @returns {Promise<Uint8Array>} */
  async fetch(path, body, { method = body === undefined ? "GET" : "POST", once, timeout = 60 } = {}) {
    const headers = { Authorization: "Bearer " + this.key, "Content-Type": "application/json" };
    if (once) headers["Idempotency-Key"] = once;
    const data = body === undefined ? undefined : JSON.stringify(body);
    // Sending can take a while when there's a lot of it.
    timeout += Math.floor((data?.length || 0) / 16384);
    for (let attempt = 0; ; attempt++) {
      let problem;
      try {
        // A redirect would turn a POST into a GET, or take the key somewhere it wasn't meant for.
        const res = await fetch(this.server + "/v1" + path, { method, headers, body: data, redirect: "manual", signal: AbortSignal.timeout(timeout * 1000) });
        const answer = new Uint8Array(await res.arrayBuffer());
        if (res.ok) return answer;
        problem = explain(this.server, res.status, answer);
      } catch (e) {
        const why = e.cause?.code || e.message;
        problem = new MailsendError(`Can't reach ${this.server}: ${why}`, /CERT|SIGNATURE/.test(why) ? "certificate" : "unreachable");
      }
      // Only what can't happen twice is tried again.
      if (attempt === 3 || !temporary(problem) || !(method === "GET" || once)) throw problem;
      await sleep(500 * 2 ** attempt);
    }
  }
}

/** An email. It has every field the API gives: from, subject, new_text, from_name, thread_id and so on. */
export class Email {
  #mail;

  constructor(mail, data) {
    this.#mail = mail;
    Object.assign(this, { html: "", error: null, refused_recipients: [], bcc: [] }, data);
    this.attachments = (data.attachments || []).map((a) => new Attachment(mail, data.id, a));
    /** Whether it was left unread on purpose. */
    this.left = false;
  }

  /**
   * Answers in the same conversation: the sender, or everyone on it. This marks it read.
   * @param {string} [text] @param {{ html?: string, everyone?: boolean, attach?: any[], once?: string }} [options]
   */
  async reply(text = "", { html = "", everyone = false, attach = [], once } = {}) {
    const body = { text, html, reply_all: everyone, attachments: await files(attach) };
    const sent = await this.#mail.call(`/messages/${this.id}/reply`, body, { once: once || crypto.randomUUID() });
    this.read = true;
    return new Email(this.#mail, sent);
  }

  async markRead() {
    await this.#mail.call(`/messages/${this.id}/read`, {}, { once: "read" });
    this.read = true;
    this.left = false;
  }

  async markUnread() {
    await this.#mail.call(`/messages/${this.id}/unread`, {}, { once: "unread" });
    this.read = false;
    this.left = true;
  }

  /** The whole conversation, oldest first, with what you sent. */
  async thread() {
    const { messages } = await this.#mail.call("/threads/" + this.thread_id);
    return messages.map((m) => new Email(this.#mail, m));
  }
}

/** A file on an email: its filename, content_type and size. */
export class Attachment {
  #read;

  constructor(mail, emailId, { id, filename, content_type, size }) {
    Object.assign(this, { filename, content_type, size });
    this.#read = () => mail.fetch(`/messages/${emailId}/attachments/${id}`, undefined, { timeout: 300 });
  }

  /** @returns {Promise<Uint8Array>} */
  read() {
    return this.#read();
  }

  /** Saves it under a safe version of its name, never over another file, and returns the path. */
  async save(folder = ".") {
    const { writeFile } = await import("node:fs/promises");
    const { join, extname } = await import("node:path");
    const content = await this.read();
    // A stranger chose the name.
    const name = this.filename.replace(/[\x00-\x1f\x7f<>:"/\\|?*]+/g, "_").replace(/^[. ]+|[. ]+$/g, "").slice(-150) || "file";
    const ext = extname(name);
    for (let n = 1; ; n++) {
      const path = join(folder, n === 1 ? name : `${name.slice(0, name.length - ext.length)} (${n})${ext}`);
      try {
        await writeFile(path, content, { flag: "wx" });
        return path;
      } catch (e) {
        if (e.code !== "EEXIST" || n === 1000) throw e;
      }
    }
  }
}

const kinds = { pdf: "application/pdf", png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", gif: "image/gif", webp: "image/webp", txt: "text/plain", csv: "text/csv", html: "text/html", ics: "text/calendar", json: "application/json", zip: "application/zip" };

async function files(attach) {
  return Promise.all(
    [attach].flat().map(async (a) => {
      if (typeof a === "string") {
        const { readFile } = await import("node:fs/promises");
        const { basename } = await import("node:path");
        a = { filename: basename(a), content: await readFile(a) };
      }
      const content = typeof a.content === "string" ? new TextEncoder().encode(a.content) : new Uint8Array(a.content);
      let binary = "";
      for (let i = 0; i < content.length; i += 32768) binary += String.fromCharCode(...content.subarray(i, i + 32768));
      const kind = a.content_type ?? kinds[a.filename.split(".").pop().toLowerCase()] ?? "";
      return { filename: a.filename, content_type: kind, content: btoa(binary) };
    }),
  );
}

function explain(server, status, answer) {
  try {
    const { error } = JSON.parse(new TextDecoder().decode(answer));
    return new MailsendError(error.message, error.code, status);
  } catch {
    return new MailsendError(`${server} answered ${status}, which isn't what a mailsend server says`, "", status);
  }
}

/** Whether the same request might work shortly. */
function temporary(e) {
  return e.code === "unreachable" || (e.status >= 502 && e.status <= 504);
}
