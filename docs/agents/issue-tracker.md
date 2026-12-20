# Issue tracker: GitHub Issues

Use [RainVector's GitHub Issues](https://github.com/Jasper-Ben/RainVector/issues) as the source of truth.

## Publish and fetch

- Publish the spec as an issue. Publish one issue per implementation ticket in dependency order. Attach each as a native sub-issue and record its blockers with GitHub's native **Blocked by** relationship.
- Apply triage as a GitHub label; see [triage labels](triage-labels.md). Use issue comments for discussion and updates.
- When fetching by issue number or URL, read the issue body and comments. Follow native sub-issue and blocking links when planning dependent work.
- Use an authenticated GitHub session with Issues write access for publishing. If using the gitignored `.env`, load `GH_TOKEN` into the process environment without printing it.

## Wayfinding

- Use a parent issue for the map (Notes, Decisions so far, Fog) and a native sub-issue per child question. Put the child's `Type:` (`research`, `prototype`, `grilling`, or `task`) in its body.
- Pick the lowest-numbered open, unclaimed child whose native blockers are closed. Mark it `Status: claimed` in its body before starting work.
- Post the answer as a comment, close the child, and add an answer summary and link to Decisions so far in the map.
