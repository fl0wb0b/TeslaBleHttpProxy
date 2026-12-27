# evcc vehicle detection by charging power

**Why:** With two cars plugged in and both starting at midnight, evcc's own detection sees two cars in the same state and gives up (`vehicle status: >1 matches, giving up`). There is no RFID and no default vehicle. The proxy knows what each car draws, so it can tell evcc which car is where.

**Goal:** the right car on each loadpoint in evcc. **Non-goals:** periodic full charge, changing charging plans or limits, identifying cars before they charge. **Anti-goal:** a wrong assignment, or a loadpoint left with a lowered current. If unclear, change nothing.

## Approaches

1. **Compare power, assign directly** (chosen). Works when both cars charge.
2. Restart evcc's detection (`PATCH /vehicle`, what `vrm-ev-proxy` does). evcc gives up again while both charge.
3. Bluetooth signal strength. Rejected: a parked car varied by 30 dB in 40 minutes.

## Behaviour

Every 60 s, only with `evccUrl` and `evccVehicles` set:

1. Read `/api/state`. Look at charging loadpoints that are not heaters. None unidentified: stop, no car is contacted.
2. Read `charge_state` of the cars not identified yet, never waking one, then read evcc again. Discard the round if a loadpoint without a known car changed by more than 500 W, so the order of the reads does not matter.
3. A car matches a loadpoint if it is `Charging` and evcc's power is within 1.1 kW of the car's plus 0.5 (`charger_power` is cut to whole kW). A pair counts if neither has another match.
4. Assign after the same pair was found in two consecutive rounds: evcc's values can be old right after the start. Free the car from its old loadpoint first, then set it, then put back mode and always-charge, which evcc overwrites.
5. **Current test, last resort:** after 5 unclear rounds in a row, once per plug-in, lower `maxCurrent` of one loadpoint by 6 A (whole amps, not below its minimum, at least 4 A), wait 90 s, read again. The one car whose current fell is there. Always put the old value back:
   - It is saved to `key/evcc-maxcurrent.json` (synced to disk) before anything is lowered, and restored after a restart, also if the feature was switched off meanwhile.
   - The file stays until evcc has shown another value than the lowered one for 2 minutes, because evcc can restart with the lowered value or get a delayed request. If evcc does not show the loadpoint, the file stays too.
   - A value the user changed meanwhile is kept.
6. Give up after 10 rounds until the car is unplugged or has not charged for 30 minutes, so a guest's car does not keep the own cars awake.
7. If evcc starts its own detection again (after a restart), identify again.

Checked with two cars starting together: 11.2 to 11.4 kW and 2.2 to 2.3 kW in evcc, 10 to 11 and 2 kW reported by the cars.

## Parts

- `internal/evcc`: evcc client, matching, loop. Gets the car reading as a function.
- `handlers.ReadChargeState`: fresh charge state through the normal command queue.
- `config`: `evccUrl`, `evccVehicles` (`VIN=name,VIN=name`). Off by default.
