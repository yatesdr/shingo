# Operator HMI Screen Creator

When a job is not already on the AMR screen during changeover, you create it yourself. The screen creator is the same form the setup screens use — it is here so a line never waits on a setup person.

## Creating the job

1. Open **Robots** in the header. The setup panel is on the Job Setup tab.
2. Tap **Add job**. The form asks for the line's process, the source window and the destination.
3. Name the job the way the line names the part — the code the part ships under, not "nut farm left".
4. Save. The job appears on the board within a poll or two.

## What a job needs to run

- A process that exists (pick it; do not type a new one)
- A source window this Edge actually works — the picker only offers your own
- A destination the fleet can route to

> A job that was created for a 45x48 carrier part or a tote part runs as soon as it is saved — if the line is not running, the job is not the reason.

## Deleting

A job nobody uses anymore is deleted from the same tab: select it, DELETE, confirm. Deleting a job never deletes the counts behind it.
