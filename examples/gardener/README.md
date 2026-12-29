# Gardener example

A simulated watering check built on the public `engine` package. A runtime
delivers moisture and pump events to one target, `gardener`, which has a state
machine. It controls no pump and uses no broker or model.

```sh
cd examples/gardener
go run .
```

Expected output:

```text
normal cycle alerts: 0
ineffective cycle alerts: 1
```

Each of the two cycles starts at 20% moisture and then turns the pump on. The
normal cycle goes on to read 23% and 27%; the ineffective one reads 20% and 20%.

Turning the pump on starts a three-minute timer for the watering period. The
timer runs on a simulated clock ([`enginetest.Clock`](../../engine/enginetest/clock.go)) that the program
advances itself, so no real time passes. If moisture has risen by less than 5
percentage points when the timer expires, the machine requests a
`watering_ineffective` action. The threshold is illustrative.

The alert goes to a fake executor. It keeps the requested actions in memory,
notifies nobody and returns an `alert.recorded` result, which comes back to the
machine as an event.
