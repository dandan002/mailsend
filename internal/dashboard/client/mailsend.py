"""Email for AI agents, through a mailsend server. One file, with nothing to install.

    from mailsend import Mailsend

    mail = Mailsend()  # with the agent's key in MAILSEND_KEY
    mail.send("ana@example.com", "Invoice 42", "Hi Ana, thanks for your order.")

    for m in mail.inbox():
        if not m.automated:
            m.reply("Thanks, got it!")
"""
# SPDX-License-Identifier: MIT

import base64
import http.client
import json
import logging
import mimetypes
import os
import re
import ssl
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

SERVER = "https://mail.example.com"

log = logging.getLogger("mailsend")


class MailsendError(Exception):
    """The server said no, or couldn't be reached. code is for programs, and the message for people."""

    def __init__(self, message, code="", status=0):
        super().__init__(message)
        self.code, self.status = code, status


class Mailsend:
    """One agent's email. The key comes from MAILSEND_KEY unless it's given."""

    def __init__(self, key=None, server=None):
        self.server = (server or os.environ.get("MAILSEND_URL") or SERVER).rstrip("/")
        self.key = key or os.environ.get("MAILSEND_KEY")
        if not self.key:
            raise MailsendError("Set MAILSEND_KEY to the agent's key, or pass it to Mailsend().")

    @classmethod
    def sign_up(cls, name, join_token, display_name="", description="", server=None):
        """Gets a new address with a join token. Save its .key: it's given only now."""
        body = {"name": name, "join_token": join_token, "display_name": display_name, "description": description}
        # Not tried again: if the answer is lost, the name is taken.
        return cls(cls("none", server).call("/agents", body)["key"], server)

    @property
    def address(self):
        return self.call("/me")["address"]

    def send(self, to, subject, text="", *, html="", cc=(), bcc=(), attach=(), once=None):
        """Sends an email. to, cc and bcc are an address or a list of them, and attach is a list of files' paths, or of
        (name, bytes). Running this again with the same once doesn't send it again."""
        body = {"to": to, "cc": cc, "bcc": bcc, "subject": subject, "text": text, "html": html, "attachments": _files(attach)}
        return Email(self, self.call("/messages", body, once=once or str(uuid.uuid4())))

    def inbox(self):
        """Each unread email, then each new one as it comes, for as long as you keep going.

        An email is marked read once your loop is done with it. If the loop fails first, it stays unread and comes again
        next time. To leave one unread on purpose, call its mark_unread()."""
        after, pause = 0, 1
        while True:
            try:
                emails = self.list(unread="true", after=after, wait=50)
            except MailsendError as e:
                if not _temporary(e):
                    raise
                log.warning("%s. Still trying", e)
                time.sleep(pause)
                pause = min(pause * 2, 30)
                continue
            pause = 1
            for m in emails:
                after = m.seq
                yield m
                if not m.read and not m.left:
                    m.mark_read()

    def unread(self):
        """What's unread now, oldest first, without waiting. It stays unread until you reply or mark it read."""
        return self.list(unread="true", limit=100)

    def list(self, **filters):
        """Emails, oldest first. The filters are the API's: direction, unread, thread_id, limit, order, after, before
        and wait."""
        wait = int(filters.get("wait", 0))
        found = self.call("/messages?" + urllib.parse.urlencode(filters), timeout=wait + 30)
        return [Email(self, m) for m in found["messages"]]

    def get(self, id):
        """One email, with its html and headers too. For one you sent, its status says how that went."""
        return Email(self, self.call("/messages/" + id))

    def call(self, path, body=None, method=None, once=None, timeout=60):
        """Any other request, such as call("/webhooks"). It's a POST if there's a body."""
        answer = self._fetch(path, body, method, once, timeout)
        try:
            return json.loads(answer)
        except ValueError:
            raise MailsendError("%s doesn't answer like a mailsend server" % self.server) from None

    def _fetch(self, path, body=None, method=None, once=None, timeout=60):
        method = method or ("GET" if body is None else "POST")
        headers = {"Authorization": "Bearer " + self.key, "Content-Type": "application/json", "User-Agent": "mailsend-python"}
        if once:
            headers["Idempotency-Key"] = once
        data = None if body is None else json.dumps(body, default=list).encode()
        request = urllib.request.Request(self.server + "/v1" + path, data, headers, method=method)
        # Sending can take a while when there's a lot of it.
        timeout += len(data or b"") // 16384
        for attempt in range(4):
            try:
                with _opener.open(request, timeout=timeout) as answer:
                    return answer.read()
            except urllib.error.HTTPError as e:
                problem = _explain(self.server, e)
            except (OSError, http.client.HTTPException) as e:
                why = getattr(e, "reason", e)
                code = "certificate" if isinstance(why, ssl.SSLCertVerificationError) else "unreachable"
                problem = MailsendError("Can't reach %s: %s" % (self.server, why), code)
            # Only what can't happen twice is tried again.
            if attempt == 3 or not _temporary(problem) or not (method == "GET" or once):
                raise problem
            time.sleep(0.5 * 2**attempt)


class Email:
    """An email. It has every field the API gives: subject, new_text, from_name, thread_id and so on."""

    _missing = {"html": "", "error": None, "refused_recipients": [], "sent_at": None, "bcc": [], "names": {}, "headers": {}}

    def __init__(self, mail, data):
        self.mail, self.data, self.left = mail, data, False

    def __getattr__(self, name):
        data = self.__dict__.get("data", {})
        if name in data:
            return data[name]
        if name in self._missing:
            return self._missing[name]
        raise AttributeError("an email has no " + name)

    def __repr__(self):
        return "<Email %s from %s: %s>" % (self.seq, self.sender, self.subject)

    @property
    def sender(self):
        """The address it's from. Check sender_verified before trusting it."""
        return self.data["from"]

    @property
    def attachments(self):
        return [Attachment(self, a) for a in self.data["attachments"] or []]

    def reply(self, text="", *, html="", everyone=False, attach=(), once=None):
        """Answers in the same conversation: the sender, or everyone on it. This marks it read."""
        body = {"text": text, "html": html, "reply_all": everyone, "attachments": _files(attach)}
        sent = self.mail.call("/messages/%s/reply" % self.id, body, once=once or str(uuid.uuid4()))
        self.data["read"] = True
        return Email(self.mail, sent)

    def mark_read(self):
        self.mail.call("/messages/%s/read" % self.id, {}, once="read")
        self.data["read"], self.left = True, False

    def mark_unread(self):
        self.mail.call("/messages/%s/unread" % self.id, {}, once="unread")
        self.data["read"], self.left = False, True

    def thread(self):
        """The whole conversation, oldest first, with what you sent."""
        return [Email(self.mail, m) for m in self.mail.call("/threads/" + self.thread_id)["messages"]]


class Attachment:
    """A file on an email: its filename, content_type and size."""

    def __init__(self, email, data):
        self.email, self.data = email, data
        self.filename, self.content_type, self.size = data["filename"], data["content_type"], data["size"]

    def __repr__(self):
        return "<Attachment %s, %d bytes>" % (self.filename, self.size)

    def read(self):
        return self.email.mail._fetch("/messages/%s/attachments/%s" % (self.email.id, self.data["id"]), timeout=300)

    def save(self, folder="."):
        """Saves it under a safe version of its name, never over another file, and returns the path."""
        content = self.read()
        # A stranger chose the name.
        name = re.sub(r'[\x00-\x1f\x7f<>:"/\\|?*]+', "_", self.filename).strip(". ")[-150:] or "file"
        stem, ext = os.path.splitext(name)
        for n in range(1, 1000):
            path = os.path.join(folder, name if n == 1 else "%s (%d)%s" % (stem, n, ext))
            try:
                with open(path, "xb") as f:
                    f.write(content)
                return path
            except FileExistsError:
                pass
        raise FileExistsError(path)


def _files(attach):
    if isinstance(attach, (str, os.PathLike)):
        attach = [attach]
    out = []
    for a in attach:
        if isinstance(a, tuple):
            name, content = a
        else:
            with open(a, "rb") as f:
                name, content = os.path.basename(os.fspath(a)), f.read()
        if isinstance(content, str):
            content = content.encode()
        kind = mimetypes.guess_type(name)[0] or ""
        if kind.startswith(("message/", "multipart/")):
            kind = ""  # an email inside an email goes as a plain file
        out.append({"filename": name, "content_type": kind, "content": base64.b64encode(content).decode()})
    return out


class _NoRedirects(urllib.request.HTTPRedirectHandler):
    """A redirect would turn a POST into a GET, or take the key somewhere it wasn't meant for."""

    def redirect_request(self, *args):
        return None


_opener = urllib.request.build_opener(_NoRedirects)


def _explain(server, e):
    try:
        said = json.loads(e.read())["error"]
        return MailsendError(said["message"], said["code"], e.code)
    except (ValueError, KeyError, TypeError, OSError, http.client.HTTPException):
        return MailsendError("%s answered %d, which isn't what a mailsend server says" % (server, e.code), "", e.code)


def _temporary(e):
    """Whether the same request might work shortly."""
    return e.code == "unreachable" or 502 <= e.status <= 504
