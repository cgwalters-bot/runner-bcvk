# runner-bcvk

> This text is LLM generated.

Run GitHub Actions jobs on your own Linux machine, each in a clean virtual machine that is thrown away afterwards. It combines GitHub's [scale set client](https://github.com/actions/scaleset) with [`bcvk ephemeral`](https://github.com/bootc-dev/bcvk), which boots a bootc container image as a stateless VM without root.

Status: design. A spike ran three jobs at once this way ([result](https://github.com/cgwalters-forge/tracker/issues/2183#issuecomment-7792417378)); so far `runner-bcvk --config FILE` only reads its configuration and prints the scale sets it would offer.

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
- **No local network.** VMs get their own podman network. Rules outside the VM reject private, link-local and carrier-grade NAT addresses, for IPv4 and IPv6. The launcher loads and checks the rules before each boot, and boots nothing if that fails.
- **Nothing of the host inside.** The only host paths a VM sees are its image, its config directory and its work disk: never a home directory or the host's container storage.
- **The credential stays out of reach.** The launcher uses a GitHub App whose only permission is the organization's self-hosted runners (read and write). Its key is readable by the launcher, not by the user that runs the VMs, and is never passed to a VM or logged.

## When things go wrong

- The VM's exit is what frees its space, not a message from GitHub. A VM that dies before taking a job must not hold its slot.
- A VM that gets no job within a few minutes is stopped, and every VM has a maximum lifetime.
- On start, the launcher reuses its existing scale sets and removes leftover VMs, disks and configs of its own.
- On SIGTERM it stops accepting jobs and lets running ones finish, up to a limit.

## Image

The VM image is an input: a bootc image with the GitHub runner and a unit that starts it from `/run/virtiofs-mnt-runner-config/github-jitconfig` and powers off afterwards. The first is the [runner VM of atomic-linux-sandbox](https://github.com/cgwalters-forge/atomic-linux-sandbox#runner-vm-experimental).

## Not planned

Other hypervisors, several machines, a warm pool, and running jobs from public repositories.

## License

Apache-2.0
