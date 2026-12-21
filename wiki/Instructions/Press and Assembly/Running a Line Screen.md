# Running a Line Screen

## Reading a tile

- **The big number** is how many parts are in the window right now. The smaller number after the slash is how many parts are in the bin when it is full.
- **The active running part number is located at the bottom of the button.**
- **A loading window** shows words instead of a number:
  - **AWAITING BIN** - a robot is bringing an empty cart to this window so you can load it. The robot may be coming from anywhere in the plant - it is not bringing parts to your line, just the empty cart.
  - **AWAITING FULL** - a robot is bringing a full cart to this window so you can unload it. Same idea: the cart comes from a storage spot, not straight from another line.
  - **LOADED** - the cart is ready.
  - **EMPTY** - the window is empty.
![A loading window's words](media/tile-words.png)

- **The color** tells you how things are going:
  - **Green** - all good.
  - **Yellow** - the window is about half full, or the line is busy with a delivery.
  - **Red** - running low, check on it.
  - **Blinking red** - the window is empty and the line is waiting. This needs attention.
![The four colors](media/tile-colors.png)

- **The small pill at the top** shows when a robot is driving to or from the tile: it says Arriving, or how many minutes until it gets there.

## The small chips on a tile

A tile can show little chips next to its number:

- **REORDER AT n: LINE IDLE** (or PAUSED, SWITCHED OFF, CHECK COUNT) - this position stopped ordering parts on its own. The number is the level it usually orders at. Ask a supervisor to turn it back on, or tap REQUEST on the tile to order once by hand.
- **NO BIN: STROKES LOGGED** - the line started counting parts at this spot before the cart got there. The count is not lost - it goes onto the cart when it arrives.
- **Robot on its way for the empty - partial follows** - a robot is coming to pick up an empty cart. Do nothing. It handles itself.

![The small chips](media/tile-chips.png)

## Starting a changeover

1. Tap the **CHANGEOVER** button at the top of the screen.
2. Pick the part the line is switching to.
3. Follow the steps on the screen, top to bottom. Each button tells you what it does.

The **STYLE** chip next to it just shows what the line is doing right now. Tapping it does not start anything.

While a changeover runs, some carts sit and wait. Leave them alone. When the changeover is done, everything goes back where it belongs. More details: **Changeover**.

## A cart with parts still in it

If a window has a cart with some parts still in it, tap the window. The screen will say UNLOAD, not CLEAR. Tap UNLOAD and the cart goes home with its parts counted.

## When a part is not on the screen

If you need a part that is not on the screen, you can add it yourself right at the line. See **Operator HMI Screen Creator**.
