"""A stand-in for Chrome in the gates: a browser that shows one page and never goes anywhere.

tided starts it in Chrome's place and speaks the DevTools protocol to it over descriptors 3 and 4,
one JSON text after another, each ended by a zero byte. A gate names it in TIDED_BROWSER through a
script of two lines, and sets FAKE_CHROME_HTML to the page. With FAKE_CHROME_LOG set to a directory,
each start writes its arguments and the commands it was given to a file of its own there.
"""
import base64
import json
import os
import sys

HTML = os.environ.get("FAKE_CHROME_HTML", "<!doctype html><html><body><h1>Rendered Page</h1></body></html>")
# A valid header of a picture of one pixel.
PNG = b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x00IEND\xaeB\x60\x82"
ANSWERS = {
    "Target.createTarget": {"targetId": "top"},
    "Target.attachToTarget": {"sessionId": "page"},
    "Page.getFrameTree": {"frameTree": {"frame": {"id": "top"}}},
    "Page.navigate": {"frameId": "top"},
    "Browser.getWindowForTarget": {"windowId": 1},
    "Runtime.evaluate": {"result": {"type": "string", "value": HTML}},
    "Page.captureScreenshot": {"data": base64.b64encode(PNG).decode("ascii")},
}
EVENTS = {
    "Page.navigate": [("Page.frameNavigated", {"frame": {"id": "top"}}), ("Page.loadEventFired", {})],
    "Emulation.setVirtualTimePolicy": [("Emulation.virtualTimeBudgetExpired", {})],
}

log = None
if os.environ.get("FAKE_CHROME_LOG"):
    log = open(os.path.join(os.environ["FAKE_CHROME_LOG"], f"chrome.{os.getpid()}.json"), "w", encoding="utf-8")
    print(json.dumps({"args": sys.argv[1:]}), file=log, flush=True)

with os.fdopen(3, "rb") as commands, os.fdopen(4, "wb") as answers:
    def say(message):
        answers.write(json.dumps(message).encode("utf-8") + b"\0")
        answers.flush()

    waiting = b""
    while True:
        piece = os.read(commands.fileno(), 65536)
        if not piece:
            break
        *whole, waiting = (waiting + piece).split(b"\0")
        for text in whole:
            command = json.loads(text)
            if log:
                print(json.dumps({"method": command["method"], "params": command.get("params")}), file=log, flush=True)
            if command["method"] == "Browser.close":
                sys.exit(0)
            say({"id": command["id"], "result": ANSWERS.get(command["method"], {}), "sessionId": "page"})
            for method, params in EVENTS.get(command["method"], []):
                say({"method": method, "params": params, "sessionId": "page"})
