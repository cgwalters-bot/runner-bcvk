# runner-bcvk

> This text is LLM generated.

`runner-bcvk` registers and polls GitHub Actions scale sets at zero capacity. It doesn't claim jobs, register runners or touch Podman. Running jobs in disposable [`bcvk`](https://github.com/bootc-dev/bcvk) VMs is deferred to the [boot prerequisites](https://github.com/cgwalters-forge/runner-bcvk/issues/12).

Use `runner-bcvk --config FILE` to preview labels or try the listener. The supplied [systemd user unit](contrib/runner-bcvk.service) is for polling only. Polling uses outbound HTTPS; there is no webhook or listening port.

## Sizes

Each size has one scale set, named `PREFIX.bcvk-TYPE` and labeled with the same name. `PREFIX` comes from the configuration and `TYPE` is a bcvk instance type. For example, a workflow would target this label once jobs can run:

```yaml
runs-on: cgwalters.bcvk-u1.large
```

| Label | vCPUs | Memory |
| --- | --- | --- |
| `cgwalters.bcvk-u1.large` | 2 | 8 GiB |
| `cgwalters.bcvk-u1.xlarge` | 4 | 16 GiB |

To print the labels offline, run `runner-bcvk --config FILE` with just `prefix` and `sizes`. To poll, provide the organization URL, runner group and GitHub App settings as well:

```json
{
  "prefix": "cgwalters",
  "sizes": ["u1.large", "u1.xlarge"],
  "url": "https://github.com/ORG",
  "runner_group": "bcvk",
  "app": {"client_id": "Iv1.…", "installation_id": 123, "private_key_path": "/path/to/app.pem"}
}
```

Use a GitHub App with the organization's **Self-hosted runners** permission (read and write). Its key must be a regular file with no group or other permissions. The launcher rejects unknown settings, invalid prefixes, unknown or repeated sizes, and URLs that aren't HTTPS organization URLs.

Before registering scale sets, the launcher verifies through the REST API that the runner group excludes public repositories. It won't open a session for a scale set belonging to another group. It logs when it starts polling at zero capacity and rechecks group visibility on job messages. If it can't confirm the group is private, the listener fails without acknowledging the message. Startup errors stop the launcher; later listener failures restart only the affected listener, with a growing delay of up to two minutes. The launcher rechecks group membership and visibility before reconnecting. On SIGTERM it cancels polling and closes its sessions.

## Network self-test

On the runner host with KVM, `bcvk`, local rootless Podman with Netavark and pasta or
slirp4netns, and `nft` on the path, run
`runner-bcvk self-test --keeper-image LOCAL_IMAGE --image VM_IMAGE`.
Use `--block PREFIX` for each additional IPv4 range to block. Both images must
be local. The keeper image must have `sleep`. Use a bootc VM image with SSH and
`curl` that stays up without runner credentials.

The test boots one disposable VM, checks that it can reach GitHub over HTTPS,
and checks that the firewall drops its connection to the private bridge address.
It reports that IPv6 is disabled on the Podman network. Keep the account's
Podman configuration unchanged while VMs run. Network readiness checks both the
running helper and one started in a temporary empty store, since Podman can
restart a helper with current settings.

The regular checks use fake commands and don't need KVM. One loads the real
rules with `nft` on a test bridge in unprivileged user and network namespaces;
it skips where `nft` or those namespaces are unavailable. On a host with SELinux
enforcing, use the self-test to verify rules load and read back in Podman's
namespace.

## Not planned

Other hypervisors, several machines, a warm pool, and running jobs from public repositories.

## License

Apache-2.0
