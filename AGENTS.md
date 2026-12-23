# Working in this repository

This repository is public. Plans, trial results and business notes do not
belong here.

- Read [CONTRIBUTING.md](CONTRIBUTING.md) first. `make verify` must pass.
- Never edit a migration that is on `main`; add a new numbered file.
- Never point a test at a real database. Two checkouts on one computer can
  test side by side with `PGENGRAM_TEST_PREFIX` set to different names.
- Say plainly what was not tested.
