// What client_test.go has the JavaScript client do: the same as client.py.
import { writeFile } from "node:fs/promises";
import { join, relative } from "node:path";
import { Mailsend, MailsendError } from "./mailsend.mjs";

const [mode, token, me, folder] = process.argv.slice(2);
const say = (...words) => console.log(words.join(" "));
const fails = async (fn) => {
  try {
    await fn();
    say("nothing went wrong");
  } catch (e) {
    if (!(e instanceof MailsendError)) throw e;
    say(e.code, e.status);
  }
};

if (mode === "signup") {
  const mail = await Mailsend.signUp(me, token, { displayName: "Cléa" });
  say(await mail.address);
  say(mail.key);
  await fails(() => Mailsend.signUp(me, token));
  await fails(() => new Mailsend({ key: "ms_wrong" }).address);
} else if (mode === "loop") {
  const mail = new Mailsend();
  let broken = false;
  while (true) {
    try {
      for await (const m of mail.inbox()) {
        say(m.subject, m.from, m.sender_verified, m.automated);
        if (m.subject === "breaks" && !broken) {
          broken = true;
          throw new RangeError("a bug in someone's agent");
        }
        if (m.subject === "later") await m.markUnread();
        if (m.subject === "answer me") say("replied", (await m.reply("You wrote: " + m.new_text)).subject);
        if (m.subject === "last") break;
      }
      break;
    } catch (e) {
      if (!(e instanceof RangeError)) throw e;
      say("failed");
    }
  }
  say("unread:", (await mail.unread()).map((m) => m.subject).join(", "));
} else if (mode === "send") {
  const mail = new Mailsend();
  const path = join(folder, "résumé.eml");
  await writeFile(path, "From: x\r\n\r\nx");
  const pdf = new Uint8Array(100000).map((_, i) => (i % 2 ? 255 : 0));
  const sent = await mail.send(["ana@x.example", "bo@x.example"], "Déjà vu ⚓", "Hi Ana", { cc: "cy@x.example", html: "<b>Hi</b>", attach: [path, { filename: "a.pdf", content: pdf }] });
  say(sent.attachments.length, ...sent.cc);
  say((await mail.send("ana@x.example", "x", "x", { once: "one" })).id === (await mail.send("ana@x.example", "x", "x", { once: "one" })).id);
  await fails(() => mail.send("ana", "x", "x"));
  await fails(() => mail.get("nope"));
} else if (mode === "files") {
  const [m] = await new Mailsend().unread();
  for (const a of m.attachments) say(a.size === (await a.read()).length, relative(folder, await a.save(folder)));
  say((await m.thread()).length, m.error, m.html === "");
} else if (mode === "away") {
  for await (const m of new Mailsend().inbox()) {
    say(m.subject);
    break;
  }
} else if (mode === "nowhere") {
  await fails(() => new Mailsend({ server: "http://127.0.0.1:1" }).address);
}
