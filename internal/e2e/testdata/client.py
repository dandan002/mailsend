# What client_test.go has the Python client do. Each line printed is something it checks.
import os
import sys

from mailsend import Mailsend, MailsendError

mode, token, me, folder = sys.argv[1:5]


def say(*words):
    print(*words, flush=True)


def fails(fn):
    try:
        fn()
        say("nothing went wrong")
    except MailsendError as e:
        say(e.code, e.status)


if mode == "signup":
    mail = Mailsend.sign_up(me, token, display_name="Cléa")
    say(mail.address)
    say(mail.key)
    fails(lambda: Mailsend.sign_up(me, token))
    fails(lambda: Mailsend(key="ms_wrong").address)
elif mode == "loop":
    mail, broken = Mailsend(), False
    while True:
        try:
            for m in mail.inbox():
                say(m.subject, m.sender, m.sender_verified, m.automated)
                if m.subject == "breaks" and not broken:
                    broken = True
                    raise ValueError("a bug in someone's agent")
                if m.subject == "later":
                    m.mark_unread()
                if m.subject == "answer me":
                    say("replied", m.reply("You wrote: " + m.new_text).subject)
                if m.subject == "last":
                    break
            break
        except ValueError:
            say("failed")
    say("unread:", ", ".join(m.subject for m in mail.unread()))
elif mode == "send":
    mail = Mailsend()
    path = os.path.join(folder, "résumé.eml")
    with open(path, "wb") as f:
        f.write(b"From: x\r\n\r\nx")
    sent = mail.send(["ana@x.example", "bo@x.example"], "Déjà vu ⚓", "Hi Ana", cc="cy@x.example", html="<b>Hi</b>", attach=[path, ("a.pdf", b"\x00\xff" * 50000)])
    say(len(sent.attachments), *sent.cc)
    say(mail.send("ana@x.example", "x", "x", once="one").id == mail.send("ana@x.example", "x", "x", once="one").id)
    fails(lambda: mail.send("ana", "x", "x"))
    fails(lambda: mail.get("nope"))
elif mode == "files":
    m = Mailsend().unread()[0]
    for a in m.attachments:
        say(a.size == len(a.read()), os.path.relpath(a.save(folder), folder))
    say(len(m.thread()), m.error, m.html == "")
elif mode == "away":
    for m in Mailsend().inbox():
        say(m.subject)
        break
elif mode == "nowhere":
    fails(lambda: Mailsend(server="http://127.0.0.1:1").address)
