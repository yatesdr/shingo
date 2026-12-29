# Operator HMI Screen Creator

When the part you are changing over to is not on the screen yet, you can set it up yourself. The form is the same one the desktop setup uses - it is here so a line never waits on a setup person.

## 1. Tap CHANGEOVER. The part list opens.

Every part the process runs is in the list. The colored pill on the right tells you if parts are available.

![The part list](media/changeover-picker.png)

## 2. Find your part and tap it.

If the pill says **Not set up yet**, this is your screen - the part runs on the process but this screen does not have it yet.

![A part that is not set up](media/part-not-setup.png)

## 3. Pick how the line runs the part.

Three ways. Pick the one that matches your line.

![How does the line run it](media/how-line-runs-it.png)

### 3A - One Part, One Spot

One part, one bin. Go to step 4.

### 3B - Two Parts, Two Spots

Two parts, one bin each. Pick the second part next. The Matching half at the top shows the part codes closest to your first pick, so the second part is usually right there. Then go to step 4.

![Picking the second part](media/second-part-pick.png)

### 3C - One Part, Two Spots

One part, two bins. The line pulls from both spots. Go to step 4.

## 4. Check the spots, then Go.

The spots the changeover needs light up. 3A lights one spot. 3B lights a spot for each part. 3C lights both spots that share the stroke. If they look right, tap Go and the changeover starts.

![The spots screen](media/spots-screen.png)

## The part is not on the process at all

The **New part** row leads the list: "Not in the list? Core adds it, then you set it up." Tap it and the form opens.

![The New part door](media/new-part-door.png)

The form asks for:

- **Part number** - already filled from what you typed; the code the part ships under, not "nut farm left".
- **Standard pack** - how many parts ride in a full bin.
- **Carrier** - pick the bin type the part ships in.
- **CATID** and **totes** - optional; fill them only when the part has them.

Tap **Add part**. Core makes the part (or tells you it already has), and the picker opens again with it on the list. Then start at step 2 with the new part.

![The New part form](media/new-part-form.png)

> A refusal is a sentence, not a number - read it. It names the field to fix, and the form can be changed and sent again.

## What the picker needs to offer the door

The New part row only appears when setup allows it: the part list is on and Core is answering. If the row is missing and no part matches, an engineer adds the part on the desktop.

## If the part is for a second window

A two-off changeover picks the second part the same way: search, and if it is not there, the door is in that list too.
