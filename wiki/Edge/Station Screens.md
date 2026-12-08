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
| `no bin` | nothing at the window - or a bare cart: the carrier with no bin on it reads as no bin, by ruling |
| `count unknown` | a bin with a part and no trusted count |

The bare-cart word is a ruling: the screens never call a cart a bin, so a
cart with no bin on it reads `no bin`. Its tap still knows what stands there
- at a stage-2 window the tap offers EMPTY ON or PARTIAL ON.

## The header badge

The badge above each window reads the same facts the cards do, so the badge
can never contradict the card: a loaded bin reads the role's word, an empty
bin reads EMPTY, an order in flight reads ARRIVING, and nothing there reads
AWAITING.

## Words that were ruled

- A cart with no bin on it reads `no bin`, never `empty cart` - the ruling
  that keeps a cart from being called a bin (2026-09-12).
- A bare cart's card says nothing about waiting for the line - a bare cart
  is not finished, so it does not wait (the 2026-10-29 ruling: its tap is
  EMPTY ON or PARTIAL ON).

## Related

- [[Edge/Loader Boards]]
- [[Reference/Two-Stage Unloaders]]
