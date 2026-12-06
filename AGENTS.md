# Instructions for coding assistants

Read `DEVEL.md` first: it holds every development rule and the one-command checks for this
repository. The design contract is `docs/ATL_Redo_Technical_Specification_v1.4.md.txt`, amended by
`docs/ATL_Lifecycle_and_Private_Parity_Spec_0.1.0.md.txt`.

- Develop strictly on `devel`; do not create or work on task branches.
- On every commit you make for ATL, use `Alex Chit Hei Wong
  <80015046+alexchwong@users.noreply.github.com>` as both author and committer.
- Retain accurate AI `Co-Authored-By:` trailers. Never include AI session URLs or
  session trailers in commit messages or pull request descriptions.
- Before pushing, inspect the raw author, committer and full message of every
  outgoing commit. Verify the identity above, accurate co-authorship, and absence
  of session URLs or trailers. Also check the description of any PR you prepare.
