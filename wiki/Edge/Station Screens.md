# Station Screens

What every word on the operator station screens means. The screens are
deliberate: a word that is on the glass was ruled on, and this page is where
the ruling and the word live together.

## Windows and carts

A **window** is one spot on a loader board. What stands at it is a **cart**
(the carrier) and, on the cart, a **bin** (the container). The screens name
the two separately on purpose - a cart is not a bin.

| What the screen says | What is actually there |
| --- | --- |
| `holds a full bin` | a bin with its part, at capacity or counted full |
| `holds a partial` | a bin with its part, below capacity |
| `holds an empty <type>` | a bin of that type with nothing in it |
| `cart here` | a bare cart - the carrier with no bin on it |
| `no bin` | nothing at the window |
| `count unknown` | a bin with a part and no trusted count |

A bare cart on a stage-2 window reads **`<type> · cart, no bin`** - for
example `32x30x34 · cart, no bin`. It names itself so nobody reads an occupied
window as an empty one. Tapping it offers **EMPTY ON** or **PARTIAL ON**: put
a bin on the cart.

An empty window of a stage-2 reads **TAP TO LOAD**: the tap opens the load
panel directly, because the only thing an empty stage-2 window is for is
receiving a carrier.

## The header badge

The badge above each window reads the same facts the card does, so the badge
can never contradict the card: a loaded bin reads the role's word, an empty
bin reads EMPTY, an order in flight reads ARRIVING, and nothing there reads
AWAITING.

## Words that were changed

- **2026-11-24** - a bare cart used to read `no bin` (the 2026-09-12 ruling
  kept a cart from being called a bin). It denied the cart's presence: an
  occupied stage-2 window read exactly like an empty one. A bare cart now
  names itself. The ruling stands - a cart is still never called a bin.

## Related

- [[Core/Daily AMR Reports]]
