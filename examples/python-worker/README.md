# A worker in Python

`worker.py` shows that nothing from Go is needed to use
[`agency serve --execute`](../../docs/architecture.md#executing-workflows). Its
API is described in [`docs/openapi.json`](../../docs/openapi.json). This is an
example, not a supported SDK.

**Each new run calls a real model, which can cost money.**

## What it does

1. It registers the workflow `python-example`, version `1`: an agent explains
   the topic in one paragraph of at most 200 words, and a worker saves it.
2. It starts a run with the topic as input.
3. It claims the worker step, counts the words and reports `saved`, after
   writing the file, or `too-long`, without writing it.
4. It prints how the run ended. Any end but `finished done` exits with a status
   other than 0.

## The operator's file

The [operator's file](../../docs/catalog.md#the-operators-file) must allow
registered workflows with the role `Writer`, and have a daily cap:

```json
"registered": {"roles": ["Writer"]},
"daily": {"max_tokens": 100000, "max_cost_usd": 1}
```

The role `Writer` needs a route: its entry in `roles`, or else `llm`.

## Run it

Python 3.9 or later, standard library only. In one terminal:

```sh
agency serve --execute --journal DIR --catalog FILE
```

In another:

```sh
python3 examples/python-worker/worker.py "How a heat pump works"
```

```
worker.py TOPIC [--out FILE] [--server HOST:PORT] [--token-file FILE] [--request-id ID]
```

| Option | Default |
| --- | --- |
| `--out` | `explanation.txt` |
| `--server` | `127.0.0.1:8090` |
| `--token-file` | `agency/serve/token` in `$XDG_STATE_HOME` or `~/.local/state` |
| `--request-id` | A random UUID. |

The token is sent to whatever listens at `--server`, unencrypted: name only
your own server on this computer.

## What to learn from it

- **The request ID.** It is printed before the run is started. A start with the
  same ID and topic gets the same run, so a client that got no answer, or was
  interrupted, runs the program again with `--request-id`: no second run, and no
  second model call. A run that already finished is only reported, and its file
  is not written again.
- **A claim is not repeated.** Other requests that got no answer are made again.
  The secret of a claim is only in its answer, so a claim whose answer was lost
  cannot be used or asked for again. If the server took it, it expires and counts
  as an attempt. If it never reached the server, no attempt was used and the same
  one is still offered: the program then ends, and you run it again with
  `--request-id`.
- **`attempts`.** The step allows 2, so after one claim expired it is offered
  again by itself. After the second the run is `lost` and waits for the
  operator, and the program ends.
- **409.** The step is not, or no longer, the worker's. The program says so and
  carries on looking at the run. The same report again is a 200.
- **Renewing.** A claim holds for a limited time, here 60 seconds. This work is
  short. Work that takes long must [renew](../../docs/architecture.md#worker-steps)
  its claim while it goes on.
