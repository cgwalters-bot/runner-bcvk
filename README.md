# runner-bcvk

> This text is LLM generated.

Run GitHub Actions jobs on your own Linux machine, each in a clean virtual machine that is thrown away afterwards. It combines GitHub's [scale set client](https://github.com/actions/scaleset) with [`bcvk ephemeral`](https://github.com/bootc-dev/bcvk), which boots a bootc container image as a stateless VM without root.

Status: design. A spike ran three jobs at once this way ([result](https://github.com/cgwalters-forge/tracker/issues/2183#issuecomment-7792417378)). `runner-bcvk --config FILE` only prints the scale sets it would offer; `runner-bcvk self-test` exercises the network in a disposable VM.

## How a job runs

1. `runner-bcvk` long-polls GitHub over outbound HTTPS. There is no webhook and no listening port.
2. When a job is assigned, it waits until the machine has room for that job's size.
3. It asks GitHub for a just-in-time runner config, which is good for one job, and boots a VM with that config on a read-only mount and a fresh work disk.
4. The VM runs the job and powers off. The launcher deletes the disk and the config.

## Sizes

Each size is its own scale set, named `PREFIX.bcvk-TYPE`: a prefix from the configuration that says whose machine it is, and a bcvk instance type. A workflow picks one with that label, for example on a machine with the prefix `cgwalters`:

```yaml
runs-on: cgwalters.bcvk-u1.large
```

| Label | vCPUs | Memory |
| --- | --- | --- |
| `cgwalters.bcvk-u1.large` | 2 | 8 GiB |
| `cgwalters.bcvk-u1.xlarge` | 4 | 16 GiB |

The configuration lists the sizes to offer; any type `bcvk ephemeral run --itype` accepts will do. Memory and work disk will also have defaults there. It is a JSON file:

```json
{"prefix": "cgwalters", "sizes": ["u1.large", "u1.xlarge"]}
```

The launcher refuses an empty prefix or one with characters other than letters, digits, `-` and `_`, an unknown or repeated size and an unknown key.

All sizes share one budget of CPUs and memory for the machine. The capacity each scale set reports to GitHub is its running VMs plus how many more would fit. Two sizes can each be given a job for the same free space, so the launcher checks the shared budget again before it boots, and starts waiting jobs in the order they arrived. A large job is therefore not overtaken forever by small ones.

## Isolation

- **One job per VM.** A VM is never reused, whatever the job's result.
- **Private repositories only.** Scale sets are registered in an organization runner group that public repositories can't use. The launcher refuses to start if it can't confirm that.
- **No local network.** VMs get their own rootless Podman network. Rules outside the VM block private, link-local, carrier-grade NAT, loopback, benchmarking, multicast, reserved and "this network" destinations, the host's own addresses, and any further IPv4 ranges it is given (so far only with the self-test's `--block`), since a local network can use public addresses. Only DNS may reach the bridge's resolver. Local DNS names may still resolve through it, but connections to the addresses they resolve to fail if those are blocked. IPv6 is disabled on the network until it can be verified, and only untagged IPv4 and ARP frames pass. The rules act before pasta or slirp4netns translate addresses to the host. `Ready` checks the running helper's arguments, even for a reused namespace, and loads and reads back the rules. If any check fails, the caller must not boot the VM.
- **Nothing of the host inside.** The only host paths a VM sees are its image, its config directory and its work disk: never a home directory or the host's container storage.
- **The credential stays out of reach.** The launcher uses a GitHub App whose only permission is the organization's self-hosted runners (read and write). Its key is readable by the launcher, not by the user that runs the VMs, and is never passed to a VM or logged.

## When things go wrong

- The VM's exit is what frees its space, not a message from GitHub. A VM that dies before taking a job must not hold its slot.
- A VM that gets no job within a few minutes is stopped, and every VM has a maximum lifetime.
- `Close` tears down the self-test's dedicated network; `RemoveLeftovers` removes only containers, Podman networks and rules with the `runner-bcvk` label, and only removes rules after their network is gone. Cleanup assumes one launcher per user. The self-test calls `Ready` and `Close`; the [launcher change](https://github.com/cgwalters-forge/runner-bcvk/pull/7) wires those into job execution and calls `RemoveLeftovers` at startup.
- On SIGTERM it stops accepting jobs and lets running ones finish, up to a limit.

## Image

The VM image is an input: a bootc image with the GitHub runner and a unit that starts it from `/run/virtiofs-mnt-runner-config/github-jitconfig` and powers off afterwards. The first is the [runner VM of atomic-linux-sandbox](https://github.com/cgwalters-forge/atomic-linux-sandbox#runner-vm-experimental).

### Network self-test

On a workstation with KVM, `bcvk`, rootless Podman with Netavark, and `nft` on
the path, run `runner-bcvk self-test --keeper-image LOCAL_IMAGE --image VM_IMAGE`,
with `--block PREFIX` for each further range to block.
Use a dedicated Podman account and keep its Podman configuration unchanged
while VMs run. `Ready` checks both the running helper and one started in a
temporary empty store, since Podman can restart a helper with current settings.
Both images must be local. The keeper image must have `sleep`. Use a bootc VM
image with SSH and `curl` that stays up without runner credentials. The test
boots one disposable VM, checks that it can reach GitHub over HTTPS, and
checks that the firewall drops its connection to a private address. It
reports that IPv6 is disabled on the Podman network. The regular checks use
fake commands and do not need KVM. One of them loads the real rules with `nft`
on a test bridge in an unprivileged user and network namespace and checks
which frames pass; it is skipped where `nft` or such namespaces are missing.
Neither runs `nft` in Podman's namespace under SELinux, which keeps `nft`
from using pipes made outside it, so on a host with SELinux enforcing the
self-test is the check that the rules load and read back.

## Not planned

Other hypervisors, several machines, a warm pool, and running jobs from public repositories.

## License

Apache-2.0
