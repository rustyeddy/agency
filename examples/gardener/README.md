# Gardener example

A simulated watering check built on the public `engine` package. A dispatcher
delivers moisture and pump events to one target, `gardener`, whose handler owns
a state machine. It controls no pump and uses no timer, broker or model.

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

`watering.elapsed` is synthetic: the program emits it itself to say that the
watering period is over, so no real time passes. If moisture has then risen by
less than 5 percentage points, the machine requests a `watering_ineffective`
action. The threshold is illustrative.

The alert recorder is a fake. It keeps the requested actions in memory and
notifies nobody.
