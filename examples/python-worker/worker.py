#!/usr/bin/env python3
"""An example worker of `agency serve --execute`. See README.md.

It registers a workflow, starts a run of it and carries out its worker step.
Each new run calls a real model, which can cost money.
"""

import argparse
import http.client
import json
import os
import re
import sys
import time
import uuid
from urllib.parse import quote, urlencode

WORKFLOW = {"id": "python-example", "version": "1"}
MAX_WORDS = 200
CLAIM_SECONDS = 60

# The workflow: an agent writes, and this program saves what it wrote.
BUNDLE = {
    "description": "Explain a topic and save the explanation.",
    "workflow": {
        **WORKFLOW,
        "initial": "writing",
        "states": {
            "writing": {"do": {"agent": "writer"}, "on": {"written": "saving"}},
            "saving": {
                "do": {"worker": "save", "attempts": 2},
                "on": {"saved": "done", "too-long": "rejected"},
            },
            "done": {"end": True},
            "rejected": {"end": True},
        },
    },
    "agents": {
        "writer": {
            "role": "Writer",
            "instructions": "Explain the topic that is the input of the workflow in one paragraph "
            "of at most %d words. The output is that paragraph alone." % MAX_WORDS,
        }
    },
}


class Failure(Exception):
    """An expected error, told in one line."""


class NoAnswer(Failure):
    """A request that got no answer. The server may or may not have acted."""


class Server:
    """The API of the server. http.client uses no proxy and follows no
    redirect, so the token goes to the named server only."""

    def __init__(self, address, token):
        self.address = address
        self.token = token

    def send(self, method, path, body):
        connection = http.client.HTTPConnection(self.address, timeout=60)
        try:
            headers = {"Authorization": "Bearer " + self.token}
            data = None
            if body is not None:
                headers["Content-Type"] = "application/json"
                data = json.dumps(body).encode()
            connection.request(method, path, body=data, headers=headers)
            response = connection.getresponse()
            return response.status, response.read()
        finally:
            connection.close()

    def request(self, method, path, body=None, again=5):
        """Return the status and the JSON of the answer. A request without an
        answer is made again, up to `again` times."""
        while True:
            try:
                status, data = self.send(method, path, body)
                break
            except (http.client.InvalidURL, ValueError):
                raise Failure("%r is not a server address: use HOST:PORT" % self.address)
            except (OSError, http.client.HTTPException) as error:
                if again == 0:
                    reason = getattr(error, "strerror", None) or type(error).__name__
                    raise NoAnswer("no answer from %s to %s %s: %s" % (self.address, method, path, reason))
                again -= 1
                time.sleep(1)
        try:
            answer = json.loads(data)
        except ValueError:
            answer = None
        if not isinstance(answer, dict):
            raise Failure("%s %s: %d, and the answer is no JSON object" % (method, path, status))
        return status, answer

    def expect(self, method, path, body=None, statuses=(200,)):
        status, answer = self.request(method, path, body)
        if status not in statuses:
            raise refusal(method, path, status, answer)
        return answer


def refusal(method, path, status, answer):
    return Failure("%s %s: %d %s" % (method, path, status, answer.get("error", "")))


def read_token(path):
    try:
        with open(path, "rb") as file:
            token = file.read()
    except OSError as error:
        raise Failure("cannot read the token file %s: %s" % (path, error.strerror))
    # The server ends the file with one newline. Nothing else is allowed.
    if token.endswith(b"\n"):
        token = token[:-1]
    if not re.fullmatch(rb"[A-Za-z0-9]+", token):
        raise Failure("the token file %s does not hold one token of letters and digits" % path)
    return token.decode("ascii")


def tell(message, token):
    """Tell on standard error of what the program carries on after."""
    print(one_line(message, token), file=sys.stderr, flush=True)


def conflict(status, answer, token):
    """Tell of a 409: the step is not, or no longer, ours."""
    if status == 409:
        tell("409: %s" % answer.get("error", ""), token)
    return status == 409


def save(server, run_id, out, unanswered):
    """Claim the worker step of the run, if it is offered, and carry it out.
    unanswered holds the step and attempt of each claim that got no answer."""
    offers = server.expect("GET", "/api/v1/offers?" + urlencode({"worker": "save"}))["offers"]
    offer = next((o for o in offers if o["run_id"] == run_id), None)
    if offer is None:
        return
    step = "/api/v1/runs/%s/steps/%d/" % (quote(run_id, safe=""), offer["step"])

    # Never made again: if the answer is lost, nobody has the secret of the
    # claim. It expires, and the step is offered once more ("attempts": 2),
    # as the next attempt. The same attempt still on offer means that the claim
    # never reached the server: end, rather than send it again or wait for ever.
    attempt = (offer["step"], offer["attempt"])
    if attempt in unanswered:
        raise Failure("the claim did not reach the server: run again with --request-id, and the ID above")
    claim = {"worker": "python-worker-%d" % os.getpid(), "seconds": CLAIM_SECONDS}
    try:
        status, work = server.request("POST", step + "claim", claim, again=0)
    except NoAnswer as error:
        tell(error, server.token)
        unanswered.add(attempt)
        return
    if conflict(status, work, server.token):
        return
    if status != 200:
        raise refusal("POST", step + "claim", status, work)

    # Work that takes long renews its claim here, with step + "renew".
    # A result may have no output, and an output may be any JSON value.
    text = work["outputs"].get("writing", {}).get("output")
    if not isinstance(text, str):
        raise Failure("the result of the state writing has no text as its output")
    words = len(text.split())
    outcome = "too-long"
    if words <= MAX_WORDS:
        try:
            with open(out, "w", encoding="utf-8") as file:
                file.write(text + "\n")
        except OSError as error:
            raise Failure("cannot write %s: %s" % (out, error.strerror))
        outcome = "saved"

    # The same report again is a 200, so it may be made again.
    report = {"claim": work["claim"], "outcome": outcome, "reason": "%d words" % words, "output": {"words": words}}
    status, answer = server.request("POST", step + "report", report)
    if not conflict(status, answer, server.token) and status != 200:
        raise refusal("POST", step + "report", status, answer)


def run(server, args):
    """Carry out one run, and return whether it ended as wanted."""
    server.expect("POST", "/api/v1/workflows", BUNDLE, statuses=(200, 201))

    print("request", args.request_id, flush=True)
    start = {"request_id": args.request_id, "workflow": WORKFLOW, "input": args.topic}
    run_id = server.expect("POST", "/api/v1/runs", start, statuses=(200, 201))["run_id"]
    print("run", run_id, flush=True)

    unanswered = set()
    while True:
        state = server.expect("GET", "/api/v1/runs/" + quote(run_id, safe=""))
        if state["status"] not in ("running", "waiting"):
            break
        if state.get("waiting_for") == "worker":
            save(server, run_id, args.out, unanswered)
        time.sleep(0.5)

    print(state["status"], state["state"], flush=True)
    if state.get("error"):
        print(one_line(state["error"], server.token), file=sys.stderr)
    return (state["status"], state["state"]) == ("finished", "done")


def one_line(message, token):
    """A message in one line, without the token whatever a server echoes."""
    text = " ".join(str(message).split())
    return text.replace(token, "[token]") if token else text


def arguments():
    state = os.environ.get("XDG_STATE_HOME") or os.path.join(os.path.expanduser("~"), ".local", "state")
    parser = argparse.ArgumentParser(
        description="Have a topic explained by a run of agency serve --execute, and save the explanation. "
        "Each new run calls a real model, which can cost money."
    )
    parser.add_argument("topic", metavar="TOPIC")
    parser.add_argument("--out", metavar="FILE", default="explanation.txt", help="default: %(default)s")
    parser.add_argument("--server", metavar="HOST:PORT", default="127.0.0.1:8090", help="default: %(default)s")
    parser.add_argument(
        "--token-file",
        metavar="FILE",
        default=os.path.join(state, "agency", "serve", "token"),
        help="default: %(default)s",
    )
    parser.add_argument("--request-id", metavar="ID", default=str(uuid.uuid4()), help="default: a random UUID")
    return parser.parse_args()


def main():
    args = arguments()
    token = ""
    try:
        token = read_token(args.token_file)
        return 0 if run(Server(args.server, token), args) else 1
    except Failure as error:
        print("worker: " + one_line(error, token), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("worker: interrupted", file=sys.stderr)
        return 130


if __name__ == "__main__":
    sys.exit(main())
