# Operations runbook

Everything an on-call engineer or a support technician needs. Written for the
0.2.x line, currently 0.2.36.

## Where things are

| Path | Contents |
| --- | --- |
| `C:\Program Files\Softafrique Backup Agent\` | `SoftafriqueBackupAgent.exe`, `restic.exe`, `validatepath.exe` |
| `C:\ProgramData\SoftafriqueBackupAgent\` | `config.yaml`, `status.json`, `agent.log`, `credentials.dat`, `remote.json` |
| `HKLM\SOFTWARE\Softafrique\BackupAgent` | InstallDir, DataDir |
| Service | `SoftafriqueBackupAgent`, auto + delayed, running as LocalSystem |
| Starts at | Install, by `StartServices`. A token-file install is enrolled before that runs. Without a token the service stays running and waits for enrollment; exiting during `StartServices` would fail the install with error 1920. The RMM script enrols after the MSI and restarts the service afterwards. |

`credentials.dat` is the only file with anything sensitive in it, and it is
DPAPI-sealed in machine scope. Sealing is not the protection: anything running as
SYSTEM or an administrator can decrypt a machine-scope blob, so the directory ACL
is the boundary. The package grants full control to SYSTEM and Administrators,
inheritable, with inheritance switched off, and nothing else. On an upgrade it
also resets existing children to inherit that DACL, because Windows does not
retroactively re-propagate a changed parent ACL to files that already exist.

The practical consequence is that reading `status.json` needs elevation. The
Tactical RMM health check runs as SYSTEM and is unaffected. A third-party
monitor running as an ordinary user cannot open it, and must be given elevation
or have an administrator copy the file out. An earlier draft of the package
granted `Users` read on the directory to solve this; it did not work, because a
non-inheritable directory ACE does not reach the files inside it.

## Uninstalling

A standalone MSI uninstall removes the service, the sealed credentials and the
agent's local state: `status.json`, `remote.json`, `config.yaml`, `agent.log` and
`restic-cache`. It leaves the customer's protected folder and the server-side
repository untouched, so history survives an uninstall and reinstall.

Before deleting `credentials.dat`, the uninstall calls `POST /withdraw` with the
device's own credentials. That disables the device at the gateway and removes it
from the repository's credential file, so restic calls start returning 401 at
once. The repository, the escrowed key and every snapshot are retained. The call
is idempotent and best effort: a machine with no network still uninstalls, with
the failure recorded in `agent.log` and the RMM job output. If that happened,
withdraw the device from the dashboard. To bring a withdrawn device back, an
administrator must call the gateway's
`/api/v1/admin/device/{device_id}/reenroll`; it is not something the agent can do
to itself.

`agent unenroll` does **not** withdraw: it is the first half of the documented
re-enrollment path. Use `agent withdraw` explicitly if a device is being
decommissioned without the MSI.

`uninstall.ps1` captures the last status line in its job output first, then
performs the same cleanup. Use `-KeepStatus` if a copy of `status.json` is needed
for a ticket; it is written to `%TEMP%`, not back into the data directory. The
old `-PurgeCredentials` switch is accepted for compatibility but the data
directory is now removed by default.

If only the credentials are removed by hand, `status -short` reports
`enrolled=false` immediately. It checks for `credentials.dat` rather than
trusting the last status file.

## Reading the status file

```powershell
Get-Content "$env:ProgramData\SoftafriqueBackupAgent\status.json" -Raw | ConvertFrom-Json
```

| Field | Read it as |
| --- | --- |
| `enrolled` | `false` means the device has no key. Nothing is being protected. `status -short` reads this from the credentials blob, not the stale file, so a leftover `status.json` cannot claim a removed device is still enrolled. |
| `server_status` | The gateway's view. Anything but `active` means backups are withheld. |
| `action_required` | Written for a human. If it is set, read it; it says what to do. |
| `last_attempt_status` | `running`, `success`, `failed`, `suspended` or `recreated`. `suspended` is not a failure: nothing was attempted. `recreated` means the protected folder was missing and was recreated, but no snapshot was taken: `last_success` did not move, `action_required` stays set, and the fix is a site visit. |
| `last_attempt_start` / `last_attempt_end` | Bracket the last attempt, so a `running` older than a few hours is a stuck restic. |
| `last_success` | When data was last actually protected. This is the field that matters. |
| `last_duration_seconds` | Wall clock, including waiting for the network. This is what to quote a customer. |
| `restic_duration_seconds` | restic's own number. Never quote this as the backup duration. |
| `consecutive_failures` | Drives the "failing" alert. |
| `repo_stats.restore_bytes` / `repo_stats.file_count` | Restore size and restic's `total_file_count` for the **latest snapshot**. restic counts directories as nodes, so `file_count` is items (files plus directories plus the snapshot root), not a pure file count. The dashboard should label it "items", not "files" or "files protected". |
| `repo_stats.repo_bytes` | Raw space the whole repository occupies, including history. |
| `repo_stats.captured_at` | When the usage numbers were read, so a stale figure is distinguishable. |
| `schedule_interval_seconds` | The effective interval after any gateway override. Use it for staleness thresholds. |
| `next_backup_time` | When the agent plans to run next. It is empty immediately after enrollment because no attempt has set a plan yet; the first scheduled run (or a failed attempt, which plans a retry) fills it. An empty value at enrollment is not a fault. |

`last_backup_status` and `last_backup_time` are the 0.1.0 names for
`last_attempt_status` and `last_success`. They are kept so monitoring written
against 0.1.0 keeps working, and will be dropped in a future major version.

A 0.1.0 `status.json` is migrated on read: the `repo` field, which held the
repository URL with the password embedded in it, is dropped and the file is
rewritten as schema 2. The 0.1.0 `password_file` is deleted on upgrade if it
lives inside the data directory.

## Changing the protected folder after install

Use the dashboard. The gateway's `backup_path` overrides the local `include` on
an enrolled device, so editing `config.yaml` on the machine is not the supported
way to change what is protected.

The MSI's **Change** is disabled in maintenance mode because the package has no
independently selectable features. That is deliberate: reinstalling just to
alter a path is more error-prone than making the change where the fleet is
managed, and an install-time change would be overwritten by the gateway anyway.
To move a device to a different folder, change `backup_path` for that device in
the dashboard and wait for the next `/config` poll (or restart the service to
fetch it immediately).

The one exception is a device that must override the gateway, which support does
by editing `include` in `config.yaml` and restarting the service. It is not a
routine change and it makes the local file differ from the dashboard, so record
why it was done.

## Common situations

### "A machine says it is not backed up"

Work down this list; each step is cheap and rules something out.

1. `status.json` → `enrolled`. If `false`, the device has no credentials: re-run
   `install.ps1` with a fresh token.
2. `server_status`. If it is not `active`, an operator suspended it at the
   gateway. `action_required` usually says more.
3. `service` state. `Get-Service SoftafriqueBackupAgent`.
4. `last_attempt_error` and `consecutive_failures`.
5. `agent.log`, last 50 lines: `Get-Content "$env:ProgramData\SoftafriqueBackupAgent\agent.log" -Tail 50`.
6. `restic` reachability by hand:

```powershell
$env:RESTIC_PASSWORD = (read the key from the dashboard; do not echo it)
& "C:\Program Files\Softafrique Backup Agent\restic.exe" snapshots
```

Do not add `--host`: it filters the list, and snapshots written before the
device-id host was introduced carry the machine hostname instead. The agent's
own `snapshots` command intentionally lists the whole repository for the same
reason.

### "Backups stopped when the gateway went down"

They should not have. A `GET /config` failure on a network error or a 5xx leaves
the last known configuration in place and the backup proceeds, and `remote.json`
means a device that boots with no network still knows its folder. If you are
seeing otherwise, the log will say whether it was a rejection (401/403, which
*is* terminal by design) rather than a transport failure.

### "It says re-enroll"

The gateway no longer accepts the device's credentials, or has withdrawn it. This
is deliberately not retried. Get a new one-time token from the dashboard and run
`install.ps1` again; the repository and its snapshots are untouched.

### "It says the protected folder was missing"

`last_attempt_status` is `recreated`. Someone deleted the folder the device was
asked to protect, and the agent recreated it rather than failing every hour
forever. The run that followed deliberately took **no snapshot**, because an
empty directory protects nothing; the device is running but not protected.

This needs a site visit: confirm the customer's data is actually in the path named
in `action_required`. If it is not, they moved or lost it, and the snapshots
before the deletion are the only copy.

`last_success` deliberately did not move, so the staleness check above will also
fire once the threshold passes. That is intended: it is the same condition seen
from the other direction. The notice clears itself on the next run that backs up
real data.

### "The backup takes four minutes but the dashboard says one second"

Check `last_duration_seconds` against `restic_duration_seconds` in
`status.json`. The first is wall clock and is the number to quote. The second is
restic's own and excludes however long the run waited on the network. A gateway
that adds a minute of latency shows up only in the first.

### "The agent will not start"

```
Get-WinEvent -LogName Application -MaxEvents 20 | Where-Object { $_.ProviderName -eq 'SoftafriqueBackupAgent' }
sc query SoftafriqueBackupAgent
```

Common causes, in order: no `config.yaml` (the MSI writes it; a manual install
must supply one), `credentials.dat` unreadable (the ACL was changed by hand), or
`restic.exe` missing from the install folder.

## Upgrading 0.1.0 to 0.2.0

The MSI is a major upgrade. It replaces the binaries and **keeps**
`%ProgramData%\SoftafriqueBackupAgent\credentials.dat`, so a patch never leaves a
working device unenrolled.

The catch is that 0.1.0 was never enrolled: it had no credentials blob, because
it had no way to talk to the gateway. So 0.1.0 to 0.2.0 is an *enrollment*, not
an upgrade. Run `install.ps1` with a token. The old `repo` line and
`password_file` in `config.yaml` are replaced; the plaintext password file is
deleted.

This is worth being precise about, because the gateway guarantees that an
unenroll-then-re-enroll returns the *same escrowed key*, and it is easy to
misread that as "0.2.0 upgrades need no token". It does not. That guarantee covers
a device the gateway already knows, and 0.1.0 is not one: the gateway holds no
key for it, so its first enrollment mints one. There is no history at risk,
because there is no gateway-side history for that device.

A `config.yaml` still carrying the retired `auto_init` key loads and ignores it.
This is deliberate: the MSI writes `config.yaml` with `NeverOverwrite`, so a
stale file from 0.1.0 is *not* replaced on a major upgrade, and refusing to start
over a key that no longer does anything would turn a cosmetic leftover into an
outage. Genuinely unknown keys are still refused.

The full procedure, including the re-enrollment case that does **not** need a new
key, is in [`JOINT-SESSION.md`](JOINT-SESSION.md).

Verify after the upgrade:

```powershell
.\scripts\rmm\health-check.ps1
Get-Content "$env:ProgramData\SoftafriqueBackupAgent\status.json" -Raw
```

There should be no `repo` field, and no `password_file` pointing inside the data
directory.

## Signing

The approved path is **Azure Artifact Signing** (formerly Trusted Signing), Basic
tier, about US$10 per month. Softafrique's internal signing platform is on hold;
do not stand up a second path while Artifact Signing is the decision.

Signing is **inactive until Microsoft completes organization identity
verification** and a Public Trust certificate profile exists. Starting that
verification is an external business/identity step and is the first deployment
gate; it cannot be done from this repository. Until it completes, the pilot MSI
and executables are unsigned and sites with SmartScreen or AppLocker enforced
may block them.

Once verification completes:

1. Create the Artifact Signing account and a **Public Trust** certificate
   profile in the account's region.
2. Grant the CI identity the **Artifact Signing Certificate Profile Signer**
   role. Being subscription Owner or Contributor is not enough, and a missing
   role is the usual cause of a `403`.
3. Configure the tag build:
   * Repository **variables**: `AZURE_CODE_SIGNING_ENDPOINT`,
     `AZURE_CODE_SIGNING_ACCOUNT`, `AZURE_CODE_SIGNING_PROFILE`.
   * Repository **secrets**: `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`,
     `AZURE_CLIENT_SECRET`.
4. Cut a tag. `scripts/sign-windows.ps1` builds `metadata.json`, signs
   `SoftafriqueBackupAgent.exe` and `validatepath.exe` before the MSI is built,
   then signs the MSI and runs `signtool verify /pa` on each file. The install
   smoke test runs after signing, so the signed package is installed as well as
   verified.

The endpoint is region-specific (`https://<region>.codesigning.azure.net/`) and
must match the account and certificate profile. A mismatch is the usual cause of
a `403`. The CI job installs the `Microsoft.ArtifactSigning.Client` dlib; a local
signer can instead install `Microsoft.Azure.ArtifactSigningClientTools` and set
`AZURE_CODE_SIGNING_DLIB` to `Azure.CodeSigning.Dlib.dll`.

The old PFX variables (`SOFTAFRIQUE_SIGNING_PFX_BASE64`,
`SOFTAFRIQUE_SIGNING_PFX_PASSWORD`) remain only as a fallback for an environment
that already has a certificate. They are not the plan and should not be
provisioned. While neither path is configured the step prints a skip and the
build stays unsigned. If you publish a signed MSI, compute its SHA256 **after**
signing; the signature changes the hash.

The script does **not** re-sign `restic.exe`. That is third-party code, and
signing it with Softafrique's certificate would assert authorship of a binary
Softafrique did not build. Sign the MSI and Softafrique's own two executables.

An MSI whose payload is unsigned will install on a pilot machine and fail on
anything with SmartScreen or AppLocker enforced, which is most managed estates.
Re-test the RMM deployment after signing, because Tactical RMM's own download
step verifies the hash it was given.

## Manual install (no RMM)

An interactive install shows a **Folder to protect** page after the license
page, pre-filled with `C:\SoftafriqueBackup`, so a hand-typed `msiexec /i` does
not silently protect an empty default folder. There is no install-location page
in the wizard: the service binary has no reason to live anywhere but Program
Files, and two similar folder prompts in a row caused a technician to install
the service into `C:\Windows`. The silent form sets the same value on the
command line:

```powershell
msiexec /i SoftafriqueBackupAgent.msi /qn BACKUPPATH="D:\CustomerData"
$env:SOFTAFRIQUE_ENROLL_TOKEN = "<one-time token>"
& "C:\Program Files\Softafrique Backup Agent\SoftafriqueBackupAgent.exe" enroll
Remove-Item Env:\SOFTAFRIQUE_ENROLL_TOKEN
Start-Service SoftafriqueBackupAgent
```

Both forms run the same `validatepath.exe` check in the execute sequence. It is
deferred, so on the interactive path a refused folder ends the install with a
rollback and the reason in the MSI log; run `validatepath.exe` by hand first to
see the sentence before committing to the path.

The check runs **before** `config.yaml` is written. A refused install therefore
leaves no config behind, and a rollback custom action removes the config if a
later step (enrollment, the ACL reset, the service start) fails after it was
written. This matters because `render-config` preserves an existing
`config.yaml` on repair and upgrade: a config left by a failed attempt used to be
treated as an on-site edit and kept, so the next install could succeed while
protecting the folder the previous attempt had been refused. As a further repair
path, `render-config` replaces an existing config whose `include` names a
protected system location such as `C:\Windows`, rather than preserving a folder
the agent will never back up.

A failed upgrade must also leave the working install alone. `RemoveExistingProducts`
is therefore scheduled with `afterInstallFinalize`: the new package has to
succeed before the old one is removed. The default schedule uninstalls the old
product before the new one is validated, so a mistyped upgrade path would take a
protected customer offline instead of simply failing the upgrade.

A directory property can end in a backslash, and a quoted command-line argument
that ends in `\` escapes its own closing quote. The MSI therefore passes the
folder as `<path>\.` to both the validator and `render-config`, and the Go side
normalises that sentinel once with `pathpolicy.NormalizeDir`. An existing
`config.yaml` that carries the old escaped value is repaired in place at the
next install, without discarding other on-site edits. The CI install job runs a
real install with a trailing separator on `BACKUPPATH`, asserts the service is
running, checks the rendered `include` value, and then uninstalls. That is the
check a compiled-table assertion cannot provide.

## OpenBao key escrow

OpenBao is Softafrique's centralized store for the per-device restic encryption
key. It is optional on a device: without an `openbao:` section the agent behaves
exactly as before and the gateway remains the only escrow. When configured, the
agent writes one KV v2 entry per device at:

```
<mount>/data/<path_prefix>/<device_id>      default:
secret/data/softafrique/backup-agent/devices/<device_id>
```

Only `encryption_key` is escrowed, alongside non-secret context (device id,
tenant, repository, backup path, agent version, escrow time). `device_password`
is never sent to OpenBao. The client can only read and write this one entry; it
has no list, delete or rotate path, so a compromised device cannot enumerate the
vault or destroy another device's copy.

Authentication is either AppRole (`role_id` in `config.yaml`, secret id in
`secret_id_file`) or a pre-issued token (`token_file`). Both secret files must be
readable only by SYSTEM and Administrators. The secret id and token are read on
use and are not written to the log or the status file. Plaintext HTTP is refused
except to localhost; an internal CA can be supplied with `ca_file`.

Enrollment escrows the key automatically. Set `openbao.required: true` to make a
failed escrow fail enrollment; the default is `false`, so a temporary vault
outage cannot stop a device from protecting data, because the gateway still holds
its own copy of the key.

Operator commands:

```powershell
# Escrow a device that enrolled before OpenBao was configured, or verify access.
& $Agent escrow

# Recover the key after a reimage and hand it to reimport (never printed).
& $Agent recover-key -out C:\Temp\device.key
& $Agent reimport -key-file C:\Temp\device.key `
    -device-password-file C:\Temp\device.pass -device-id dev-01HQ8K2M4P
Remove-Item C:\Temp\device.key, C:\Temp\device.pass
```

Forward OpenBao audit logs to Wazuh from the OpenBao host; that is a server-side
configuration, not an agent setting. Escrow and recovery are auditable in OpenBao
under the path above, so an unexpected read of a device's key is visible there.

## Pre-deployment credential rotation

**This is a hard gate. No customer deployment until it is signed off.** A
pilot built with development credentials can hand a customer a device whose
credentials are already in a developer's shell history, a CI log, a test tenant
or a shared password manager.

Rotate all of the following, not only the gateway password:

| Credential | Where it lives | Rotate / revoke |
| --- | --- | --- |
| Gateway development tenant credentials | gateway admin/dashboard, developer notes | issue a fresh tenant, revoke the dev tenant's admin and device credentials |
| Enrollment tokens used in testing | dashboard, RMM test jobs, shell history | revoke unspent tokens; never reuse a token across environments |
| Test repository/device passwords | test gateway, test hosts | delete test devices, let production enrollments mint new ones |
| Azure Artifact Signing service principal | GitHub Actions secrets `AZURE_CLIENT_ID` / `AZURE_CLIENT_SECRET` | create a production-only signer identity with the Certificate Profile Signer role; retire the development one |
| OpenBao AppRole secret id or token | `secret_id_file` / `token_file` on each device, OpenBao admin | issue a fresh secret id or token for production, revoke the development one, and prove the old value is rejected |
| GitHub Actions secrets and variables | repository settings | rotate `AZURE_*` and any legacy `SOFTAFRIQUE_SIGNING_*` values; confirm old values no longer sign |
| Tactical RMM API/deploy credentials | RMM settings, CI | rotate and re-scope to the production tenant |
| TLS/domain and storage administrative credentials | registrar, dedicated storage server | rotate before the storage server serves customer repositories |

Procedure:

1. Inventory every credential class above and record the owner and the last
   rotation date.
2. Issue the production credential; do not copy the development value.
3. Update the vault, the gateway and CI to the new value.
4. Revoke the old value and prove it fails: a request with the old enrollment
   token or device password must be rejected, not merely unused.
5. Record the sign-off in the deployment ticket. A deployment with an unsigned
   rotation record does not proceed.

The repository itself contains no real development credentials. The secrets in
`docs/`, unit tests and examples are placeholders (`9f2c4a7b1d8e`,
`smtl_9f2c1d4e7a8b4c0f`, and similar); they are not valid anywhere. That is not
a substitute for the rotation above, because the credentials that matter live in
the gateway, Azure and CI, not in Git.

## What still needs a human or a server-side decision

* **Retention — decided.** Twelve monthly recovery points for now, extended
  later. Retention is a server-side job run from a trusted machine with a
  different credential; the agent remains append-only and has no `forget` or
  `prune` path. Until that job is implemented, storage still grows without
  bound, so implementing the 12-month schedule is the remaining work. The safe
  direction while it is missing is to keep everything.
* **Backup storage — decided.** Use a dedicated backup storage server for now,
  and move the storage to a remote server later. The agent only ever uses the
  repository URL that `/enroll` returns, so the move is a gateway/storage change
  and does not require reinstalling agents.
* **Key escrow — decided.** Softafrique retains a copy of each device's recovery
  key in a secure vault with restricted, audited access. Customers are told
  plainly that Softafrique holds these keys so it can help restore their data if
  they lose access to their device. Retrieval remains an operator action: the
  agent never fetches the key during a backup. When OpenBao is configured, an
  operator can pull the key with `agent recover-key` and feed it to
  `agent reimport`; without OpenBao, `reimport` still takes it as a file.
* **Certificate-based TLS pinning.** Go enforces TLS 1.2 minimum. There is no
  pin, so a machine trusting a rogue CA could be intercepted. Deferred until
  mohsin decides whether the gateway will publish a stable certificate chain.
* **A human walk-through of the installer.** CI installs, repairs and uninstalls
  the MSI, asserts the compiled UI tables, and proves the folder checks hold, but
  a person still has to walk the wizard on a real Windows host before release;
  see [`JOINT-SESSION.md`](JOINT-SESSION.md). The RMM path does not use the UI:
  `install.ps1` prompts for `-BackupPath` in PowerShell and installs with `/qn`.
* **The fixed-disk check, on a real machine.** The policy is confirmed: fixed
  disks only, a network share refused unless somebody opted in, and optical or
  removable drives refused with no opt-in. It lives in `internal/pathpolicy` and
  is applied twice — by `validatepath.exe` on what a technician typed, and by the
  agent on every path before restic is handed it — so the installer and the
  running agent cannot disagree.

  It uses `GetDriveType`, so the volume half exists only in the Windows build;
  off Windows `internal/pathpolicy` applies the share half and passes the volume
  half through, which is stated in `volume_other.go` rather than hidden. The
  assertions are in `volume_windows_test.go` and run on the `windows-latest` CI
  job. **None of that is a real Server 2019 with a real DVD drive**, which is the
  machine this bug came from. Do that before GA: see
  [`JOINT-SESSION.md`](JOINT-SESSION.md).
* **Windows test coverage on CI.** DPAPI, the named mutex, the service wrapper
  and the volume-type classifier are vetted with `GOOS=windows` and tested
  natively on `windows-latest`, but they are not tested on a real domain-joined
  Server 2019. Do that before GA: see [`JOINT-SESSION.md`](JOINT-SESSION.md).
* **Creating an SMB share from the installer.** Not built, and nothing depends on
  it. A share has to exist and be shared before the install, and the machine
  account has to have been granted access to it — the opt-in covers the sites that
  need one. See
  [`gateway-contract.md`](gateway-contract.md#5-fixed-disk-policy-for-the-protected-folder).
