# Alpha feature toggle design

Alpha features let people try experimental work before the azd team commits to it. The goal is enough real usage to
learn whether a feature's design, functionality, and user experience work.

## What alpha promises

- Each feature sits behind a flag, and people must opt in.
- There are no stability guarantees. Behavior and configuration can change without notice.
- There's no commitment to move a feature to beta. Removing the code is a valid outcome.
- Alpha features fit work that isn't business critical.

To turn features on, list them, or add one, see [Alpha features](../../../../docs/concepts/alpha-features.md).
For graduation criteria, see [Feature stages](../../../../docs/concepts/feature-stages.md).