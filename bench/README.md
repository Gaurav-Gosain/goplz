# lspbench

lspbench drives language servers over LSP from a JSON plan and logs each
step as a JSON line. The numbers in the goplz README come from this module.

## Reproduce the README numbers

On Linux, with Go and git on PATH, from the root of the goplz repository:

    bench/run.sh /tmp/goplz-bench

The script needs about 3 GB of memory and 2 GB of disk. It does these steps:

1. Builds goplz from the checkout and installs gopls v0.24.0 into the work directory.
2. Clones golang.org/x/tools v0.53.0 twice. The second clone stands for another worktree.
3. Runs each plan in plans/ twice. The first run fills the caches. The numbers come from the second run.
4. Prints the machine, the versions, a report for each run and a comparison of the answers.

Set GOPLZ or GOPLS to measure other binaries.

## What the plans do

- gopls.json: one gopls process. It opens five files, waits until the server
  is quiet, sends 96 requests of each method, then changes the signature of a
  function and waits for the diagnostics in its callers.
- goplz.json: the same steps with goplz. Five clients connect to one daemon:
  three on the first clone and two on the second.
- gopls-first.json and goplz-first.json: a new server on warm caches. The
  report gives the time from the start of the server to its first answer.

Memory is the resident memory of the server process: the gopls process, or
the goplz daemon. The short-lived goplz worker processes are not counted.
A server is quiet when it has sent no message and used less than 5% CPU for
5 seconds.

## Commands

    lspbench run -plan PLAN.json [-out LOG.jsonl]
    lspbench report LOG.jsonl...
    lspbench compare A-results.jsonl B-results.jsonl

A plan is a JSON array of steps. run expands $VAR in the plan from the
environment. compare reads the results files that a queries step writes.
It compares definition, implementation and references as sets of locations,
and hover by the first line of its code block.
