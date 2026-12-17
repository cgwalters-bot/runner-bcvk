Read `README.md` first: it is the design, and a change to behavior updates it.

- This is Go because GitHub's scale set client is. Keep it one small binary with few dependencies, and call `bcvk` and `podman` as commands.
- The isolation section of the README lists security boundaries. Failing to set one up must stop the VM from booting, never log a warning and continue.
- Never log or pass on a command line a just-in-time config, token or key.
- Never commit a host name, network address or other detail of a particular machine. Those belong in the private configuration of whoever runs it.
- Tests use a fake GitHub service and a fake `bcvk`; they need no credential and no KVM.

Run `just check` before handing back a change; workflow changes also need `just workflows-check`.
