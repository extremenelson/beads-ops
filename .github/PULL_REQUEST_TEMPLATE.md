<!--
Fixing a vulnerability? Stop, and report it privately first: see SECURITY.md.
CONTRIBUTING.md says what gets merged and which checks to run.
-->

## What and why

<!-- What changes, and what goes wrong without it. Add "Fixes #123" if there is an issue. -->

## How I checked it

<!-- Commands you ran and what you saw. Say what you did not test. CI runs the test suites, so don't paste their output. -->

## Checklist

<!-- Delete the lines that don't apply. -->

- [ ] A person has read this whole diff and can answer questions about it.
- [ ] Changes to `bops/` pass the checks in CONTRIBUTING.md §4, and a bug fix has a test that fails without it.
- [ ] A change in behavior, output or exit codes also updates `SPEC.md`.
- [ ] A change users will notice has a `changelog.d/` fragment, and `CHANGELOG.md` is untouched.
- [ ] `.beads/` and `vendor/` are untouched.
