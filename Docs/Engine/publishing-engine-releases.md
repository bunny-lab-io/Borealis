# Publishing Engine Releases

Test changes first with a private development build. Use a release candidate (RC) to verify the published installation path once the intended behavior works in a representative live environment. GitHub calls an RC a **pre-release**. Each release has its own Git tag, installer and verified files.

## Choose Release Channel

| Channel | Example | GitHub settings |
| --- | --- | --- |
| Qualification | `2026.12.1-rc.10` | Select **Pre-release**. |
| Stable | `2026.12.1` | Select **Latest**. |
| Stable hotfix | `2026.12.1.1` | Select **Latest**. |

Start each month at revision 1. Increase the revision for each normal release. Start RC and hotfix numbers at 1 for each version.

## Prepare Source

For the first clustering release, state the fresh-install requirement in both the candidate and stable release notes. Link to [Updating the Engine](updating-the-engine.md). Keep the original standalone installation and backups intact. Subsequent releases must retain compatible upgrade paths within this generation.

Link the [platform support matrix](../index.md) in both sets of notes. Windows supports UltraVNC, RDP, Registry, patching and eligible uninstall actions. Linux supports package inventory and refresh only. Linux package modification and patching are deferred, Remote Desktop is unsupported and Registry does not apply.

Before merge, verify an eligible current-generation source and immutable target, update order, interruption and supported retry. Check schema expansion and deferred finalization. After authorized stable publication, promote the entire qualification cluster and verify every active node reaches the stable tag and commit before schema finalization. Verify data, identity and service continuity and test a separate clean stable install.

=== "Prepare via GitHub"

    1. Open [Borealis on GitHub](https://github.com/bunny-lab-io/Borealis). Select the tested branch for an RC or `main` for stable.
    2. Open **Commits** and copy the full commit SHA. Check the workflow results for that commit under **Actions**.
    3. Check the [release manifest](https://github.com/bunny-lab-io/Borealis/blob/main/Data/Engine/release-manifest.json) on the selected branch for the supported K3s version and database changes.
    4. Check **Settings → General → Releases** for immutable releases. Open **Releases** and note the current stable version and next unused tag.

=== "Prepare via CLI"

    Run these commands in Bash from a clean Borealis checkout with GitHub CLI installed. Use the branch you tested for an RC and the tested commit on `main` for a stable release. Enter a new tag in the format shown above.

    ```bash
    gh auth status
    git status --short
    git log -1 --oneline
    gh release list --limit 5
    read -rp "New release tag: " RELEASE
    SOURCE_SHA="$(git rev-parse HEAD)"
    gh run list --commit "$SOURCE_SHA"
    gh api repos/bunny-lab-io/Borealis/immutable-releases --jq .enabled
    ```

    Continue when the working tree is clean, the required checks passed for this commit and immutable releases are enabled. Check the supported K3s version and database changes in `Data/Engine/release-manifest.json`.

## Publish Qualification Candidate

=== "Publish via GitHub"

    1. Open **Actions → Package Engine Release Assets → Run workflow**.
        - Select the tested branch. Enter the new RC tag and the full commit SHA in the preparation field.
        - Run the workflow once. Check the source SHA on the completed run and download the attachments artifact.
        - Extract the ZIP. Verify the 48 files against the packaging results. The files are grouped in six folders.
    2. Open **Releases → Draft a new release**.
        - Enter the new RC tag. Under **Target → Recent Commits**, choose the exact tested commit.
        - Enter the tag as the title, add the test scope and select **Pre-release**.
        - Save the draft. A new tag entered here is created when you publish. Use the prepared files from step 1.
    3. Edit the draft. Attach the individual files from all six folders. Save it again and check the target, file count, sizes and checksums. Stop if you cannot verify a digest.
    4. Select **Publish release**. Confirm the RC is marked **Pre-release** and the previous stable release still shows **Latest**. Check the signed release and installer before testing.

=== "Publish via CLI"

    Create a draft for the exact commit. Run this example only for a new RC tag. Keep the same shell open for the remaining steps.

    ```bash
    git tag -a "$RELEASE" "$SOURCE_SHA" -m "Borealis $RELEASE" &&
    git push origin "refs/tags/$RELEASE" &&
    gh release create "$RELEASE" --verify-tag --target "$SOURCE_SHA" \
      --draft --prerelease --latest=false --title "$RELEASE" --generate-notes
    ```

    If you already prepared and verified the files, upload them from a directory containing only the release attachments.

    ```bash
    read -rp "Verified attachment directory: " ASSETS
    test -n "$ASSETS" && test -f "$ASSETS/SHA256SUMS" &&
    gh release upload "$RELEASE" "$ASSETS"/*
    ```

    Otherwise, run **Package Engine Release Assets** once to build and attach the files to the draft.

    ```bash
    gh workflow run publish-engine-release-assets.yml --ref "$RELEASE" -f "release=$RELEASE"
    gh run list --workflow publish-engine-release-assets.yml --branch "$RELEASE" --limit 1
    ```

    Wait for the upload or build to finish. Check the draft title, notes, target and files. Compare all 48 filenames, sizes and SHA-256 digests with the packaging results. Include the installer, SSH bootstrap, production images, K3s inputs, external images and Ubuntu packages.

    ```bash
    gh release view "$RELEASE" --json isDraft,isPrerelease,targetCommitish,url
    gh release view "$RELEASE" --json assets --jq '.assets[] | [.name,.size,.digest] | @tsv'
    ```

    Publish the verified draft. Confirm the previous stable version is still **Latest**.

    ```bash
    gh release edit "$RELEASE" --draft=false --prerelease --latest=false &&
    gh release verify "$RELEASE" &&
    gh release list --limit 5
    ```

    Test a [clean installation](deploying-the-engine.md) or select **Cluster Management → Updates → Qualification Engine Version** on an eligible cluster.

## Publish Stable Release

=== "Publish via GitHub"

    1. Repeat **Prepare Source** on `main`. Check changes since the RC and repeat affected tests.
    2. Use the stable tag for the tested commit. The packaging workflow requires an existing Git tag. If it is missing, use the tag creation commands in **Publish via CLI** first.
    3. Open **Releases → Draft a new release**, choose the existing stable tag, add release notes and select **Latest**. Save the draft.
    4. In **Actions → Package Engine Release Assets**, select `main` and enter the stable tag. Use the default draft upload mode. The workflow builds fresh stable files and attaches them to the draft.
    5. Check the completed run, target and all file digests. Select **Publish release**. Confirm the stable tag shows **Latest**. Verify the signed files and test a fresh installation.

=== "Publish via CLI"

    After qualification, repeat **Prepare Source** on `main` with the new stable tag. Check any changes since the RC and repeat affected tests. Build fresh files for the stable version.

    ```bash
    git fetch origin main &&
    git merge-base --is-ancestor "$SOURCE_SHA" origin/main &&
    git tag -a "$RELEASE" "$SOURCE_SHA" -m "Borealis $RELEASE" &&
    git push origin "refs/tags/$RELEASE" &&
    gh release create "$RELEASE" --verify-tag --target "$SOURCE_SHA" \
      --draft --title "$RELEASE" --generate-notes &&
    gh workflow run publish-engine-release-assets.yml --ref main -f "release=$RELEASE"
    ```

    Wait for packaging to finish. Repeat the draft checks above. Confirm the stable tag and all file digests before publishing.

    ```bash
    gh release edit "$RELEASE" --draft=false --latest &&
    gh release verify "$RELEASE" &&
    gh api repos/bunny-lab-io/Borealis/releases/latest --jq .tag_name
    ```

    The last command should print the new stable tag. Verify the installer on a fresh host. Use the stable update in Cluster Management to complete promotion.

## Correct Release Failure

If a draft upload stops, compare the uploaded files with the inventory and add only missing files. Stop if a checksum differs. After publication, you can correct the title or notes. For code or file changes, publish a new version. Never move a published tag or replace its files.

??? example "Detailed Codex Breakdown"

    ### Release identifiers

    | Channel | Tag format | GitHub status | Intended use | Engine installer assets |
    | --- | --- | --- | --- | --- |
    | Stable | `YYYY.MM.REVISION` or `YYYY.MM.REVISION.HOTFIX` | Normal release | Supported standalone installs and cluster updates | Required |
    | Qualification | `YYYY.MM.REVISION-rc.N` or `YYYY.MM.REVISION.HOTFIX-rc.N` | Pre-release | Standalone and clustered qualification before stable publication | Verified standalone installer, node bootstrap and production images |
    | Local development snapshot | `dev-<64-character SHA-256>` | Engine-local | Explicitly selected, unsupported development candidate | Digest-bound local inventories and archives |
    | Legacy development baseline | `dev-<first-12-commit-characters>` | Not a GitHub release | Initial cluster baseline and HMR restoration | Not applicable |

    `REVISION` counts normal releases published during calendar month. `HOTFIX` counts focused corrections based on one normal release. `N` starts at `1` and increases for each qualification candidate built for same intended stable version. These values express publication order, not semantic major, minor, or patch scope. See [Security Policy](https://github.com/bunny-lab-io/Borealis/blob/main/SECURITY.md).

    !!! tip "Qualification and stable publication"
        For the first clustering release, follow [Prepare Source](#prepare-source). Freeze reviewed source and complete mandatory checks for that commit. Prepare and verify assets, then obtain explicit distribution approval before creating a tag, draft or immutable pre-release. Only the published immutable candidate qualifies through the release installer. Local snapshots and prepared attachments provide development evidence.

        Record integrated results and independent review before asking for merge authority. After merge, verify `main` ancestry, tree, required checks and rebuilt provenance. Requalify affected paths if the tree or packaged behavior changed. Stable publication requires a separate decision. For routine releases without pre-merge acceptance, use reviewed `main` source for both channels.

    The initial rolling source floor is `2026.12.1` for the first supported release line. Confirm the calendar base before freezing. Keep the floor aligned with the oldest supported source when preparing subsequent releases. Preserve exact K3s compatibility, one-release skew, verified ancestry and the development snapshot exit checks. A matching version alone cannot authorize a transition.

    ### Reuse pinned packaging inputs

    An isolated Linux build worker can retain verified K3s downloads, external OCI blobs and frozen Ubuntu packages between builds. Give the build account its own private directory on a provisioned filesystem. Set the following environment variables before running the ordinary node packagers.

    | Variable | Value |
    |---|---|
    | `BOREALIS_BUILD_ARTIFACT_CACHE` | Absolute path to the build account’s mode-0700 object directory |
    | `BOREALIS_BUILD_CACHE_MAX_BYTES` / `BOREALIS_BUILD_CACHE_MAX_OBJECTS` | Cache byte and object budgets for this worker |
    | `BOREALIS_BUILD_CACHE_RESERVE_BYTES` / `BOREALIS_BUILD_CACHE_RESERVE_INODES` | Capacity that must remain available for staged output, other workloads and recovery |
    | `BOREALIS_BUILD_INPUTS_OFFLINE=1` | Require these inputs to be present before packaging |

    When the filesystem reports no inode counts, the cache cannot verify a positive inode reserve. Use a filesystem that reports inode capacity when that reserve is required. With a zero inode reserve, file creation still has to succeed and the byte and object budgets still apply.

    Derive the budgets from available capacity after accounting for the running Engine, retained releases, build workspace and expanded outputs. The packagers verify each input against the checked-out pin and still run their native archive checks. A missing offline input or damaged object stops packaging. Build outputs are independent files. Existing release publication and deployment checks apply.

    ### Development before publication

    Use the private catalog for integration and recovery trials. A fix starts another development iteration. Create no release, draft or tag. Require separate operator authorization for live actions and eventual distribution. Record failures and interventions alongside successful observations.

    1. Verify the PR head and mandatory checks. Select a compatible installed base or a validated untagged fresh base and a distinct validated descendant. Review their diff. Use a clean source mirror with both commits and any retained release ancestor. Keep credentials outside the worker.
    2. Build all five families using the command below with `--base-sha "$SERVING_COMMIT"`. Use the matching packagers. Record both commits, the tree, the full `dev-` identity, manifest digest and component digests. Run both checks below before guest reuse. The proof root contains the candidate directory.
    3. For a fresh host create the empty catalog and opt-in file described below before installing the exact base with `sudo bash Engine.sh --network-mode local --dev-commit "$SERVING_COMMIT"`. Verify production serving, identities and checkpoint recovery. Import the verified generation on the original coordinator with its installed helper. Convert through Cluster Management and confirm one voter, no learners and healthy storage before promotion.
    4. Promote through Cluster Management. Compare serving revision, node-manager, image manifests and actual workload digests with the selected package before paired admission. Record any retained image references. Joining hosts consume coordinator artifacts without a workstation service. For subsequent iterations build against the actual serving commit.
    5. Retain the serving and rollback generations, active operation inputs and required evidence. Retire temporary worker staging only after verified import and independent retention. Stop unused workers. Never delete catalog objects by age or remove a generation while references are uncertain.

    ```bash
    python3 Tests/tools/build_engine_development.py verify "$BUILD_OUTPUT/$CANDIDATE" &&
    "$VERIFIER" development-candidate-proof --repository bunny-lab-io/Borealis \
      --source-sha "$LOCAL_COMMIT" --candidate "$CANDIDATE" --root "$BUILD_OUTPUT"
    ```

    ### Compare retained first-boot inputs offline

    `Tests/tools/engine_input_plan.py` provides a read-only comparison after existing authentication. Supply `inspect_inputs` with the local Git repository, expected `Root` (repository, channel, tag or development generation, source commit and tree), media directory and, for published media only, the independently authenticated attachment map of names to `Content` (SHA-256 and byte length). Never derive the expected root from the incoming directory. It neither authenticates a publisher nor grants deployment rights.

    The comparison uses the development verifier and existing producer locks, roles and names. It binds bootstrap, application and external OCI archives, K3s installer, binary and image archive, both Ubuntu suites, build recipes and pinned manifests. An OCI manifest digest cannot replace an archive hash. Source scripts in Git do not establish that the private channel can deliver the automatic joining script. The PostgreSQL operand is distinct from both the CNPG operator and the legacy database image. Account for its actual platform manifest and layers before the first Pod, WebUI base digests, generated Agents, first-host package and tool acquisition and source history separately. Require proved first-boot consumption before changing the installer. Public asset consolidation has its own later review.

    `Tests/tools/engine_boot_inputs.py` reuses the OCI pin resolver with independently retained PostgreSQL index, platform manifest and configuration. Check the selected Linux/AMD64 layers with the native image verifier before activation. A descriptor is not an available layer. Verify the private WebUI base layout and its blobs. Bind all Node stages, lockfile and Dockerfile. A floating tag does not prove equality with a pinned offline build. Compare platform layer identities before deciding reuse.

    The disconnected `producer_inputs` and `webui_command` path reads `Data/Engine/K3s/cluster/initial-images.json` from the authenticated source revision. Use Node 22.24.0 for all three Node stages in both producers. Verify the index, AMD64 manifest, configuration, expanded layers, cross-stage references, source tree, npm seed and effective recipe. This does not change the active offline build or authorize a public channel change. Keep the CNPG version tag plus immutable index for admission and use the index alone for content-addressed transport.

    `delivery_descriptor` commits the exact whole artifact and ordered parts to the existing release, scope, recipient and validity interval. `receive_delivery` requires the independently authenticated commitment and current authorization. A descriptor received beside the bytes cannot authenticate itself. Resume verified extents under the original capacity checks. Never publish partial content or skip the final digest on reuse.

    Private C2 preparation uses `build_engine_development.py build --protected-inputs <absolute-producer-directory>` in the isolated development worker only. The directory supplies bounded OCI metadata under `documents/<sha256>` and the checked Linux amd64 Node layout under `node/`. The fixed build uses the Git tree of the selected private revision, the matching lock-specific npm cache, the common pinned Node recipe and the protected Go and Site Worker selectors. Reuse verified dependency families where compatible. A public image with similar paths cannot substitute for a protected executable. The source ref is private to the disposable checkout. The delivery identity exists only after the ordinary inventories and artifacts have been verified. Keep the independently inspected PostgreSQL operand outside the exact catalog, then bind it and the named quorum overlay to the first-server input plan. This producer path confers no launch authority.

    The protected producer checks the content of each applicable Linux/x64 npm archive against its SHA-512 lock entry before it projects either WebUI build. `with_operand` binds the PostgreSQL operand to the authenticated source and the inspection of the local archive. Keep the version tag and index digest together in the CNPG manifest. The transport uses the digest and verifies the selected platform manifest and configuration. `InitialPostgresArchive.Stage` reuses the recipient's reservation, stream verification and cleanup for local preparation. Missing byte or inode capacity information stops staging. These paths remain disconnected from live installation.

    `verify_host_inputs` rechecks the selected K3s triplet and reads each Ubuntu package from its verified archive in lock order without extracting or executing it. `changed_families` is advisory. Review removed inputs as well as new ones. Existing producer rules still control dependency-aware role reuse, and an unchanged build plan still requires complete target verification.

    For private C2 first boot, reconstruct the destination independently with `protected_destination`. Start with the authenticated development catalog. Add the reviewed controller overlay from `Data/Engine/K3s/cluster/protected/quorum.json` at the approved Git revision and the inspected PostgreSQL operand archive. Keep both outside the catalog directory. Reject duplicate names, a different revision, a changed overlay or an operand that disagrees with the pinned native inspection.

    `Tests/tools/engine_transfer_probe.py` binds the complete plan, target, fingerprint, operation, generation, attempt and validity interval in `boot_scope`. The isolated Linux sender and receiver use `offer_boot` and `receive_boot` over a Unix socket. Both compare `SO_PEERCRED` with the independently supervised process ID, effective user and group. Peer identity authenticates the local exchange only. Source approval and release signature checks remain with the existing verifier.

    The sender verifies every whole source before committing its ordered part maps. The receiver checks those commitments, locks its scratch, rehashes retained extents and requests only missing or corrupt parts under a bounded retry budget per object. Reject incorrect range boundaries, whole responses to partial requests or changed authority. Reconnect after an interrupted frame. Without authenticated part hashes use existing whole-object acquisition. Verify the final digest even on reuse. A verified destination should require zero payload bytes on a second pass. Staging confers no installation, automatic joining or publication authority.

    Use approved isolated scratch with measurable byte and inode capacity. For example, verify the intended ext4 mount identity, available blocks, available inodes and both reserves before staging. If a filesystem reports no inode capacity, keep the guard in force. Never redirect the working set to the operating system drive.

    For a same-build lifecycle demonstration keep the generation fixed through first boot, ordinary restart and both admissions. Schedule the single-member upgrade separately or after a qualifying shrink when equivalent. Preserve independent publication and stable schema-finalization checks.

    ### Package a local development revision

    In an isolated Linux build worker, give the development packager a local Git repository and revision. A local commit is sufficient. The worker freezes that commit before opening any build inputs. Uncommitted or untracked files stay outside the snapshot. Keep operational credentials, the operational database and privileged cluster sockets outside the worker. For a changed application image, mount a dedicated, resource-limited BuildKit worker socket at `/run/borealis-buildkit/buildkitd.sock` inside the build worker and make `buildctl` available. Keep the daemon and its persistent layer cache separate from the operational Engine runtime.

    ```bash
    mkdir -p "$BUILD_OUTPUT"
    python3 Tests/tools/build_engine_development.py build \
      --source "$SOURCE_REPO" --revision "$LOCAL_COMMIT" --output "$BUILD_OUTPUT"
    ```

    For a managed development deployment, use this complete build command in place of the joining-only example. Set `ARCHIVES` to the frozen host package input directory. Use the repository Python dependencies, including PyYAML, for packaging, verification and import.

    ```bash
    mkdir -p "$BUILD_OUTPUT" &&
    python3 Tests/tools/build_engine_development.py build \
      --source "$SOURCE_REPO" --revision "$LOCAL_COMMIT" \
      --base-sha "$SERVING_COMMIT" --archives "$ARCHIVES" --output "$BUILD_OUTPUT"
    ```

    Use the printed directory name as `CANDIDATE`. Verify the history prerequisite from your source checkout with `git bundle verify "$BUILD_OUTPUT/$CANDIDATE/upgrade/borealis-node-development-history.bundle"`. Confirm that the prerequisite is the serving commit and the candidate ref points to the selected descendant.

    To reuse a retained immutable release, add `--reuse-release "$RETAINED_RELEASE"`. Unchanged roles retain their original image reference and digest. The packager compares their tracked build inputs and file modes before reuse.

    For an offline WebUI rebuild, mount the verified Linux AMD64 Node OCI layout and the npm download cache read-only under `/build-inputs/webui`. Name the layout directory for the pinned Node manifest SHA-256 and the cache directory for the frozen frontend `package-lock.json` SHA-256. Seed the latter using the locked public packages on the same platform with lifecycle scripts disabled. The build worker runs the normal dependency installation and production compilation offline. A missing or damaged required package stops the build.

    The command prints the published local directory. Use `verify DIRECTORY` with the same tool to check its source binding and content identity. A complete five-family package has a `dev-` identity derived from its manifest. Select `--family host_package` to exercise only frozen Ubuntu packaging. A partial build has a `components-` identity. Neither form publishes a GitHub tag. The native `borealis-node-manager development-candidate-proof` command verifies the complete local catalog and all artifact digests. This read-only check leaves installation, operation authority and cluster health untested. Check the installed reader and approved channel before deployment. Automatic joining prerequisite delivery still requires a published release and the original controller credential. A manually prepared private pair cannot prove this path.

    ### Deploy a retained development snapshot

    A coordinator running the development-aware API, controller and native helper can select a local snapshot under **Cluster Management**. For an existing member, build with `--base-sha "$SERVING_COMMIT"` as well as the target revision. This packages the fast-forward Git history and binds deployment compatibility to the snapshot. A joining-only package omits this history and cannot be selected for an existing member.

    For a fresh source installation, build one complete candidate with a distinct descendant revision and the exact installation commit as its base. Both commits must contain readers for every inventory in the candidate. Verify the candidate with the matched native helper before installation. Configure the catalog opt-in before the first deployment. During Enable Cluster the Engine verifies a compatible immutable release ancestor through GitHub and records its version for the first managed update. The verified update still requires the usual consent, outage acknowledgement and health gates.

    The importing account needs its own cache path and all four budget variables from **Reuse pinned packaging inputs**. Check `df -h` and `df -i` for the staging and cache filesystems. A filesystem reporting zero available inodes fails the capacity check even with free bytes. Use a budgeted workspace with measurable inode headroom. Verify reader access through the read-only catalog mount. The private cache parent should remain inaccessible to the application.

    On a lab Engine explicitly enabled for development, the administrator creates `/var/lib/borealis-artifacts/candidates` with owner root, group 64646 and mode 0750. Use the private, budgeted artifact store on the same filesystem. Import the chosen output with the installed trusted packager and native verifier. Run the import outside the build account.

    ```bash
    python3 Tests/tools/retain_engine_development.py --runtime-catalog \
      --source "$BUILD_OUTPUT" --references /var/lib/borealis-artifacts/candidates \
      --candidate "$CANDIDATE" --source-sha "$LOCAL_COMMIT" \
      --verifier /usr/local/sbin/borealis-node-manager
    ```

    ??? note "Reduce repeat uploads to an Engine with retained development media"
        Transfer to one Engine at a time when guests share storage. If the destination still retains a previous candidate in its artifact cache, use the matching previous directory on the build host to list only the new files. Keep the full build available until import succeeds. Set `STAGING` to a fresh private upload directory on the build host and `TRANSFER_LIST` to a private temporary file outside the build output.

        ```bash
        python3 Tests/tools/build_engine_development.py transfer-list "$BUILD_OUTPUT/$CANDIDATE" \
          --retained "$PREVIOUS_DIRECTORY" > "$TRANSFER_LIST" &&
        (cd "$BUILD_OUTPUT" && xargs -r -d '\n' -a "$TRANSFER_LIST" cp --parents --reflink=auto -t "$STAGING" --)
        ```

        Use absolute paths for these variables. Upload the staged candidate to a fresh private directory on the Engine and use that directory as the source for the usual catalog import. The transfer list always includes the new identity and manifest. The importer checks cached bytes and verifies the complete candidate before publication. If the cache lacks a required object, transfer the complete candidate to fresh staging and repeat the import. Investigate any digest mismatch before continuing. Never copy directly into the catalog.

    When enabling local snapshots on an existing cluster, verify that its installed Borealis resource definitions support the full 68-character development identity. Older installations can display a snapshot and then stop at preflight with a Kubernetes 422 on `spec.targetRelease`. From the approved, snapshot-aware source on the coordinating Engine, preview and apply the managed definitions before the first local deployment. Stop for review if the API reports a field ownership conflict.

    ```bash
    sudo k3s kubectl apply --server-side --dry-run=server --field-manager=borealis-engine -f Data/Engine/K3s/cluster/crds.yaml
    sudo k3s kubectl apply --server-side --field-manager=borealis-engine -f Data/Engine/K3s/cluster/crds.yaml
    ```

    During a development member update, Borealis checks the running node-manager against the helper packaged with the selected snapshot. An unchanged running helper and matching service unit can retain their socket across the update. A changed helper uses the verified bootstrap bundle. Development promotion checks the running executable and revision before directing workloads to the candidate. A member running an older helper may need the controlled lab activation procedure when first adopting this behavior.

    To opt in, install a root-owned `/etc/borealis/development-catalog.env` containing the following single line followed by a newline. Apply through the normal managed helper activation and node workload rollout. The API and controller receive read-only access to the verified generations. The build worker keeps its own separate directories.

    ```text
    BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES=/var/lib/borealis-artifacts/candidates
    ```

    Before inspecting a replacement host on a private build, verify the same serving generation on every surviving Engine that serves the API. Use the catalog import and managed rollout above for any survivor missing the generation or its read-only mount. The controller stages the release through the API service. A request can reach either survivor, even when the original controller holds the complete package. A missing catalog can stop staging before host preparation begins.

    Select the exact snapshot, review its source commit and type `DEPLOY DEVELOPMENT`. A one-member cluster requires an explicit outage acknowledgement. Rolling deployment retains the previous runtime image manifest and advances the serving manifest after workload promotion. The WebUI identifies a serving development snapshot as unsupported, with full release validation pending.

    To leave development, select a supported whole-cluster forward update whose published source includes the serving commit and meets the rolling, database and health gates. After successful promotion and completion of any distribution or recovery obligations, the administrator can remove the opt-in configuration on the next managed rollout. Verify exit from development on the specific supported predecessor before relying on it.

    ### Rehearse the installation lifecycle privately

    1. On a clean host, follow [development installation](deploying-the-engine.md#install-from-a-development-branch) at the validated base commit with the catalog enabled. Use the intended production network mode. Complete first-run setup and record the original database, application and trust identities.
    2. Restart the standalone host normally. Verify the same storage, authenticated access and workload readiness. Leave completed Pods in place. Enable clustering through the ordinary one-member workflow and check database routing, original identities, Site Worker readiness and Healthy 1/1.
    3. Promote the verified descendant through the local catalog. Recheck the serving revision, pinned images and data before expanding. For development media, follow [manual preparation and inspection](managing-engine-clusters.md#provision-a-minimal-joining-host) for the two clean targets. Confirm the pinned plan, the three voters, replication, storage placement and sustained application health.

    The initial private conversion uses locally built images. A published installation stages the release images. Both use the same conversion workflow when their implementation matches. Preserve the image and source identities at each transition. Private results cannot establish published download integrity, release staging or **Prepare prerequisites and inspect** on Minimal hosts. Exercise those paths on the authorized immutable build.

    ### Provision the isolated image worker

    Enable this worker only on an explicitly authorized development Engine. The coordinating Engine can keep its existing cluster and HMR settings while the worker builds inert artifacts.

    1. Review the Ubuntu package transaction with `apt-get -s --no-upgrade --no-install-recommends install uidmap`. Install the signed package and its required dependencies. The Engine01 lab added `uidmap` and `libsubid4` only.
    2. Create a locked, dedicated account with `useradd --system --add-subids-for-system --create-home --user-group --home-dir /var/lib/borealis-build --shell /usr/sbin/nologin borealis-build`. Protect the home with mode `0700`. Verify one non-overlapping range of at least 65,536 entries in each of `/etc/subuid` and `/etc/subgid`. Use the ranges allocated on this Engine. Check `id borealis-build` and `sudo -l -U borealis-build`; the account belongs only to its private group and has no sudo rules.
    3. Verify the distribution's existing RootlessKit AppArmor profile is loaded. Install the pinned upstream Linux AMD64 `buildctl` and `buildkitd` executables under the root-owned directory `/var/lib/borealis-build-tools/v0.35.1/`. Verify the compressed archive SHA-256 `b248c2b91698aafef11818fe8b681dc5e341581f7d5676709ff45ca1f29b0408` before extracting either executable.
    4. Mount a bounded private filesystem at `/var/lib/borealis-build/state`, owned by the build account. Size it against current free bytes, inodes, expected layers and operational reserves. The lab used a newly created private 4 GiB ext4 backing file mounted with `nodev,nosuid`. After a reboot, remount the same retained filesystem before starting the worker. The service checks for this mount and stays stopped when it is absent.
    5. Install the supplied `borealis-buildkit.service` under `/etc/systemd/system/`. Create its root-owned `resources.conf` drop-in and `/etc/borealis-buildkit/buildkitd.toml` using measured host headroom. Select the native OCI snapshotter, set `max-parallelism`, enable cache GC below the filesystem limit and disable the containerd worker. The lab allowed two CPUs, 2 GiB RAM, zero swap and 256 tasks. The worker has a private network with no external route. Stage verified build inputs before an offline build.
    6. Run `systemctl daemon-reload` and start only `borealis-buildkit.service`. As the build user, run `buildctl --addr unix:///run/borealis-buildkit/buildkitd.sock debug workers`. Verify non-root execution using a real build and check that the Engine workloads and database remain healthy. Mount only this dedicated socket in an authorized packager with its own resource limits. Keep the operational sockets, database configuration and shared identity outside both workers.

    Stop the dedicated service to suspend development building. Its persistent cache and the deployment's independently retained recovery generation survive stopping the worker. This setup alone creates no cluster operation and changes no serving image.

    ### Check repository protection

    Repository immutable releases setting applies when draft becomes published release. Publication locks:

    - Associated Git tag to exact commit.
    - Every uploaded release asset against replacement or deletion.
    - Release identity through GitHub-generated release attestation.

    GitHub still permits edits to release title, release notes, latest designation, and pre-release designation. Borealis requires tag shape and GitHub pre-release status to agree, so do not turn `*-rc.N` into normal release or stable dotted tag into pre-release.

    Setting is not retroactive. Releases published before enablement remain mutable and cannot satisfy stable `Install-Engine.sh` or Cluster Management immutable-release checks. Publish a new version for verified installation or cluster update.

    GitHub documents locked fields, generated attestation, and draft-first publication under [Immutable releases](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases).

    !!! danger "Published version cannot be repaired in place"
        After publication, do not move tag, replace asset, or delete and recreate same release. GitHub prevents tag-name reuse even after immutable release is deleted. Publish next `-rc.N`, monthly revision, or hotfix instead.

    Confirm repository protection before creating release:

    ```sh
    REPOSITORY="bunny-lab-io/Borealis"
    gh api "repos/${REPOSITORY}/immutable-releases" --jq '.enabled'
    ```

    Expected output is `true`.

    ### Source and pre-merge checks

    Stable releases require a reviewed commit reachable from `main`. Qualification releases normally use the same source path. Confirm clean checkout, current source SHA, release manifest, and successful required checks before tagging.

    ??? note "Qualification before merge"
        When an issue requires live acceptance before merge, an operator may approve an immutable qualification release from that issue's unmerged PR. Record approval, the PR, exact full commit SHA, successful required checks, completed review and live acceptance criteria in the tracking issue before creating the draft. Verify the candidate descends from the cluster baseline. Use a separate implementation checkout; do not move the deployed checkout to the PR branch.

        This exception permits lab qualification only. Keep the PR open until its live acceptance passes. Tag and assets remain immutable, rollout still uses Cluster Management, and stable publication still requires `main` ancestry. A source change requires checks and review appropriate to that change plus a new candidate tag. Never borrow validation from another commit or merge early to make a release eligible.

    ```sh
    REPOSITORY="bunny-lab-io/Borealis"
    git switch main
    git pull --ff-only
    test -z "$(git status --porcelain)"
    SOURCE_SHA="<approved full commit SHA>"
    test "$(git rev-parse HEAD)" = "$SOURCE_SHA"
    printf '%s\n' "${SOURCE_SHA}"
    git show HEAD:Data/Engine/release-manifest.json
    ```

    `Data/Engine/release-manifest.json` must declare `cluster_compatible: true` and include intended channel under `allowed_release_channels`. Review minimum rolling version, version-skew window, database migration phase, K3s baseline, and required probe conformance for every release.

    Qualify the exact K3s baseline declared by that source commit. Fresh installs currently default to `v1.36.3+k3s1`; earlier lab evidence on `v1.36.4+k3s1` does not qualify a release declaring `v1.36.3+k3s1`. An upgraded cluster requires a manifest matching its verified current version. Engine redeploy preserves installed K3s and never downgrades it to the fresh-install default.

    ### Qualification distribution

    Qualification release exercises same immutable Git source consumed by cluster rolling update. Keep it marked **Pre-release**, never **Latest**. It remains unsupported and never becomes stable by changing GitHub pre-release checkbox. Save a draft, attach and verify every required asset, then publish.

    ### Prepare once and publish the verified files

    Use this path for a pre-merge release candidate (RC). GitHub calls it a **pre-release**. The [RC10 preparation run](https://github.com/bunny-lab-io/Borealis/actions/runs/50069035280) used this path. Use the separate [stable procedure](#publish-stable-release) for a stable release. Never run the direct draft packaging workflow again for a prepared candidate.

    1. **Freeze the reviewed revision.** Use Bash, authenticated Git and GitHub CLI, jq, Python 3.12 or newer and a clean checkout. Verify the remote PR head, required checks, review and release settings. Record the tree, workflow hash, source SHA and intended tag. Choose the next unused RC number. Inspect existing tags, drafts and workflow runs before dispatch. Stop on any unexpected difference. Use an access-controlled evidence directory outside Git.

    ```bash
    set -euo pipefail
    umask 077
    REPOSITORY=bunny-lab-io/Borealis
    PR=522
    SOURCE_SHA='<approved full commit SHA>'
    RELEASE='<approved YYYY.MM.REVISION-rc.N>'
    PREVIOUS_RELEASE='<previous immutable tag with matching pins>'
    OUT="$(mktemp -d "$HOME/borealis-release.XXXXXXXX")"
    echo "$OUT"
    gh api "repos/$REPOSITORY/pulls/$PR" > "$OUT/pr.json"
    REF="$(jq -r .head.ref "$OUT/pr.json")"
    test "$(jq -r .head.sha "$OUT/pr.json")" = "$SOURCE_SHA"
    test "$(git rev-parse HEAD)" = "$SOURCE_SHA"
    test -z "$(git status --porcelain)"
    git rev-parse 'HEAD^{tree}'
    sha256sum .github/workflows/publish-engine-release-assets.yml
    gh api "repos/$REPOSITORY/immutable-releases" | jq -e '.enabled == true'
    gh api "repos/$REPOSITORY/commits/$SOURCE_SHA/check-runs?per_page=100" > "$OUT/checks.json"
    jq -r '.check_runs[] | [.name,.head_sha,.conclusion] | @tsv' "$OUT/checks.json"
    gh api "repos/$REPOSITORY/releases/latest" --jq '{id,tag_name}' > "$OUT/latest.before"
    ```

    2. **Prepare without publishing.** Confirm every mandatory check passed on this exact SHA, including the required gate. RC10 had 31 successful checks. Omit either seed flag if its pins changed. The workflow must exist on the default branch. Record the run ID returned by dispatch. Verify its event, repository, branch, revision and inputs before taking its artifact.

    ```bash
    gh workflow run publish-engine-release-assets.yml --repo "$REPOSITORY" --ref "$REF" \
      -f "release=$RELEASE" -f "prepare_sha=$SOURCE_SHA" \
      -f "host_package_seed=$PREVIOUS_RELEASE" -f "external_image_seed=$PREVIOUS_RELEASE"
    ```

    3. **Retain the producer output before it expires.** Keep the ZIP, run metadata, original manifests and digest inventory. The current workflow groups 48 attachments in six directories. Reject missing files, paths outside these groups, duplicate basenames and checksum discrepancies.

    ```bash
    RUN='<verified run ID>'
    gh run watch "$RUN" --repo "$REPOSITORY" --exit-status
    gh api "repos/$REPOSITORY/actions/runs/$RUN" > "$OUT/run.json"
    jq -e --arg sha "$SOURCE_SHA" --arg ref "$REF" '
      .head_sha==$sha and .head_branch==$ref and .event=="workflow_dispatch" and
      .conclusion=="success" and .path==".github/workflows/publish-engine-release-assets.yml"
    ' "$OUT/run.json"
    gh api "repos/$REPOSITORY/actions/runs/$RUN/artifacts" |
      jq -e --arg n "$RELEASE-attachments" --arg sha "$SOURCE_SHA" '
        [.artifacts[] | select(.name==$n and .expired==false and .workflow_run.head_sha==$sha)]
        | if length==1 then .[0] else error("ambiguous artifact") end' > "$OUT/artifact.json"
    ID="$(jq -r .id "$OUT/artifact.json")"
    gh api "repos/$REPOSITORY/actions/artifacts/$ID/zip" > "$OUT/rc.zip"
    echo "$(jq -r '.digest | capture("^sha256:(?<hex>[0-9a-f]{64})$").hex' "$OUT/artifact.json")  $OUT/rc.zip" | sha256sum -c -
    python3 - "$OUT" <<'PY'
    import collections, pathlib, re, shutil, sys, zipfile
    out = pathlib.Path(sys.argv[1])
    dest = out / "attachments"
    dest.mkdir()
    with zipfile.ZipFile(out / "rc.zip") as z:
        paths = [pathlib.PurePosixPath(n) for n in z.namelist()]
        groups = {"borealis-engine-release": 4, "borealis-node-bootstrap": 2,
                  "borealis-node-images": 10, "borealis-node-k3s": 4,
                  "borealis-node-external": 24, "borealis-node-host-packages": 4}
        if (collections.Counter(str(p.parent) for p in paths) != groups or
                len({p.name for p in paths}) != 48 or
                any(not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*", p.name) for p in paths)):
            sys.exit("Unexpected attachment layout")
        for p in paths:
            with z.open(str(p)) as src, (dest / p.name).open("xb") as dst:
                shutil.copyfileobj(src, dst)
    PY
    (cd "$OUT/attachments" && sha256sum -c SHA256SUMS && LC_ALL=C sha256sum -- * > ../inventory.sha256)
    sha256sum "$OUT/inventory.sha256"
    ```

    4. **Verify the actual contents.** Follow the asset checks below. Compare installer scripts to the checkout and bootstrap tree to the commit. Verify the manager checksum, archived source and changed files. Exercise applicable regressions from the extracted archive. Check each OCI manifest, configuration and layer digest, platform and ordered layer list. Check frozen package member hashes and K3s pins. Verify shipped dependency versions and static output in isolated, offline, read-only runtime probes without credentials. For RC10 this included the checkpoint observer, Worker PyJWT import and pip check, browser file hashes and absence of a usable Vite server. Standalone production installs build locally and can differ from the archived images. Verify actual cluster digests separately.

    5. **Obtain explicit qualification distribution approval.** Recheck the PR head and confirm no tag or draft collision. Save reviewed notes in `$OUT/notes.md`. Create an annotated tag, push only that tag and explicitly bind the draft to the frozen commit.

    ```bash
    test "$(gh api "repos/$REPOSITORY/pulls/$PR" --jq .head.sha)" = "$SOURCE_SHA"
    test -s "$OUT/notes.md"
    git tag -a "$RELEASE" "$SOURCE_SHA" -m "Borealis $RELEASE"
    git push origin "refs/tags/$RELEASE"
    gh release create "$RELEASE" --repo "$REPOSITORY" --verify-tag --target "$SOURCE_SHA" \
      --draft --prerelease --latest=false --title "$RELEASE" --notes-file "$OUT/notes.md"
    DRAFT="$(gh release view "$RELEASE" --repo "$REPOSITORY" --json databaseId --jq .databaseId)"
    gh api "repos/$REPOSITORY/releases/$DRAFT" | jq -e --arg t "$RELEASE" --arg s "$SOURCE_SHA" \
      '.draft and .prerelease and .tag_name==$t and .target_commitish==$s and (.assets|length)==0'
    gh release upload "$RELEASE" "$OUT"/attachments/* --repo "$REPOSITORY"
    ```

    6. **Compare the complete draft before publishing.** If interrupted, fetch the same draft by ID and compare every existing name, state, byte count and digest. Upload only absent files using explicit paths. Stop on conflicts. Never use `--clobber`, move a tag or upload a second build. Keep the exact approved source if resuming after a branch change and obtain review of the discrepancy.

    ```bash
    check_rc() {
      gh api "repos/$REPOSITORY/releases/$DRAFT" > "$OUT/$1.json"
      test "$(gh api "repos/$REPOSITORY/commits/$RELEASE" --jq .sha)" = "$SOURCE_SHA"
      jq -e --arg t "$RELEASE" --arg s "$SOURCE_SHA" --arg phase "$1" '
        .tag_name==$t and .target_commitish==$s and .prerelease and
        (if $phase=="draft" then .draft else (.draft==false and .immutable==true) end) and
        (.assets|length)==48 and all(.assets[]; .state=="uploaded")
      ' "$OUT/$1.json"
      (cd "$OUT/attachments" && sha256sum -c ../inventory.sha256)
      (cd "$OUT/attachments" && while read -r digest file; do
        printf "%s\t%s\tsha256:%s\n" "$file" "$(stat -c %s "$file")" "$digest"
      done < ../inventory.sha256) | LC_ALL=C sort > "$OUT/local.tsv"
      jq -r '.assets[]|[.name,.size,.digest]|@tsv' "$OUT/$1.json" | LC_ALL=C sort > "$OUT/$1.tsv"
      diff -u "$OUT/local.tsv" "$OUT/$1.tsv"
    }
    check_rc draft
    ```

    7. **Publish once and verify.** Run only after the draft comparison passes. Compare all signed asset names and digests with the inventory. Check public download URLs, the actual installer selection and native release reader. Retain the release ID, tag object, checks, run, artifact, inventory hash and remaining live requirements in the tracker. A failed post-publication check blocks deployment.

    ```bash
    gh release edit "$RELEASE" --repo "$REPOSITORY" --draft=false --prerelease --latest=false
    check_rc published
    gh release verify "$RELEASE" --repo "$REPOSITORY" 2>&1 | tee "$OUT/attestation.log"
    gh api "repos/$REPOSITORY/releases/latest" --jq '{id,tag_name}' > "$OUT/latest.after"
    diff -u "$OUT/latest.before" "$OUT/latest.after"
    ```

    ### Alternative direct draft packaging

    Use this alternative only if there is no prepared artifact. Do not repeat the tag, draft or publication steps above.

    Record the current stable **Latest** release before creating the draft. If none exists, record the authenticated endpoint's 404 response; authentication or network failures do not prove absence.

    ```sh
    REPOSITORY="bunny-lab-io/Borealis"
    RELEASE="YYYY.MM.REVISION-rc.1"
    SOURCE_SHA="<approved full commit SHA>"
    test "$(git rev-parse HEAD)" = "$SOURCE_SHA"

    # Retain this result for the post-publication comparison.
    gh api "repos/${REPOSITORY}/releases/latest" --jq '{id,tag_name}'

    git tag -a "${RELEASE}" "${SOURCE_SHA}" -m "Borealis ${RELEASE}"
    git push origin "refs/tags/${RELEASE}"

    # Draft first. Draft remains unpublished while metadata is inspected.
    gh release create "${RELEASE}" --repo "${REPOSITORY}" \
      --verify-tag --draft --prerelease --latest=false \
      --title "${RELEASE}" --generate-notes
    gh release view "${RELEASE}" --repo "${REPOSITORY}" \
      --json tagName,isDraft,isPrerelease,targetCommitish,url

    # Package source, helper and production images before publication.
    gh workflow run publish-engine-release-assets.yml \
      --repo "${REPOSITORY}" --ref "${RELEASE}" -f "release=${RELEASE}"
    gh run list --repo "${REPOSITORY}" \
      --workflow publish-engine-release-assets.yml \
      --event workflow_dispatch --branch "${RELEASE}" --limit 5
    ```

    When a previous immutable release contains the same frozen Ubuntu package set, pass `-f "host_package_seed=$PREVIOUS_RELEASE"` at dispatch. The runner checks the published archive digest and every package against the target lock before expensive image builds. A mismatch stops packaging. For an existing draft whose tagged workflow predates this option, dispatch the reviewed workflow from the approved integration ref and keep `-f "release=$RELEASE"` pointed at the original tag. The producer checks out the target tag for every release artifact.

    For unchanged external image pins, use `-f "external_image_seed=$PREVIOUS_RELEASE"` to reuse published OCI archives. The runner compiles the verifier from the target tag, verifies each archive against its published GitHub digest and the target's image pins, and generates the new inventory from those proofs. Missing archives or a changed pin stop packaging before application images are built.

    Before publication, wait for packaging to pass. Inspect the standalone installer, launcher, install manifest and SHA256SUMS, then the node bootstrap archive/manifest, `borealis-node-images-linux-amd64.json`, all nine `borealis-node-image-<service>-linux-amd64.oci.tar` assets, the four K3s assets, all23 external OCI archives with `borealis-node-external-images-linux-amd64.json`, and both Ubuntu package inventories and archives, named `borealis-node-host-packages-ubuntu-<suite>-linux-amd64` for `noble` and `resolute` with `.tar` and `.json` suffixes. Verify GitHub asset digests and matching release/source identities. Packaging requires Docker Buildx and builds production images once in an isolated builder. K3s binary and bundled images use the release's pinned baseline. These assets are intended for delivery by the existing Engine; operators do not download or execute them on joining hosts. Packaging alone does not qualify SSH enrollment.

    For manual attachment through the GitHub UI, dispatch the same packaging workflow from the reviewed branch with `release` set to the intended RC tag and `prepare_sha` set to the exact workflow commit. This mode creates a local tag on the runner and returns the files as a downloadable Actions artifact. It leaves remote tag creation, draft attachment and publication to the maintainer. If upstream mirrors have retired pinned Ubuntu packages and you hold the verified package bytes locally, set `host_package_seed=local` for this manual workflow. The resulting artifact is marked `without-host-packages`. Run the host-package producer below with `--archives` pointing to the two suite directories of pinned packages, using the same local tag and source SHA. Include both generated archives and inventories before uploading. Download the runner artifact, extract it and attach the complete set of individual files to the draft. Check their names, sizes and digests before publication.

    ??? note "GitHub UI draft when workflow dispatch or tag creation is unavailable"
        In GitHub's **New release** page, enter the approved qualification tag and title. Under **Target > Recent Commits**, select the approved commit and verify its full SHA. Choose **Pre-release**, then **Save draft**. Never choose **Latest** or leave a moving branch as the draft target.

        Saving a UI draft with a new tag does not create the Git tag. GitHub creates it at publication, but the packaging workflow checks out an existing tag. Do not publish an empty immutable release to unblock that checkout. If separate authenticated tag creation and workflow dispatch are unavailable, run the same five packagers below and upload their outputs to the draft through the authenticated GitHub UI.

        Use a separate packaging checkout on an authorized Linux AMD64 build host. Requirements match the workflow: Git, Python 3.12, Go 1.25.12, Docker with Buildx, `zstd`, and access to the pinned dependency sources. The image packager creates and removes its own builder; existing deployed or imported images are not release assets. Keep output and temporary files outside the source checkout and provide space for the builds and all archives.

        ```sh
        set -eu
        REPOSITORY="bunny-lab-io/Borealis"
        RELEASE="YYYY.MM.REVISION-rc.1"
        SOURCE_SHA="<approved full 40-character commit SHA>"
        SOURCE_CHECKOUT="/path/to/clean/pinned/checkout"
        GO_BIN="/path/to/go1.25.12/bin/go"
        test "$(git -C "$SOURCE_CHECKOUT" rev-parse HEAD)" = "$SOURCE_SHA"
        test -z "$(git -C "$SOURCE_CHECKOUT" status --porcelain)"

        PACKAGING_ROOT="$(mktemp -d)"
        PACKAGING_SOURCE="$PACKAGING_ROOT/source"
        git clone --no-local --no-tags --depth=1 --no-checkout \
          "$SOURCE_CHECKOUT" "$PACKAGING_SOURCE"
        git -C "$PACKAGING_SOURCE" checkout --detach "$SOURCE_SHA"
        # Local tag only: no push or release publication occurs here.
        git -C "$PACKAGING_SOURCE" tag "$RELEASE" "$SOURCE_SHA"
        test "$(git -C "$PACKAGING_SOURCE" rev-parse "refs/tags/$RELEASE^{commit}")" = "$SOURCE_SHA"

        python3.12 -m venv "$PACKAGING_ROOT/venv"
        PYTHON="$PACKAGING_ROOT/venv/bin/python"
        "$PYTHON" -m pip install --disable-pip-version-check \
          -r "$PACKAGING_SOURCE/Tests/requirements-policy.txt"
        "$PYTHON" "$PACKAGING_SOURCE/Tests/tools/build_engine_release_assets.py" \
          --release "$RELEASE" --source-sha "$SOURCE_SHA" --repository "$REPOSITORY" \
          --engine-script "$PACKAGING_SOURCE/Engine.sh" --bootstrap-script "$PACKAGING_SOURCE/Install-Engine.sh" \
          --output-dir "$PACKAGING_ROOT/assets/installer"
        for family in bootstrap image k3s external; do
          "$PYTHON" "$PACKAGING_SOURCE/Tests/tools/build_node_${family}_assets.py" \
            --source "$PACKAGING_SOURCE" --release "$RELEASE" \
            --source-sha "$SOURCE_SHA" --repository "$REPOSITORY" \
            --go-bin "$GO_BIN" --output-dir "$PACKAGING_ROOT/assets/$family"
        done
        "$PYTHON" "$PACKAGING_SOURCE/Tests/tools/build_node_host_package_assets.py" \
          --source "$PACKAGING_SOURCE" --release "$RELEASE" \
          --source-sha "$SOURCE_SHA" --repository "$REPOSITORY" \
          --output-dir "$PACKAGING_ROOT/assets/host-packages"
        ```

        Every packager must exit successfully. The current qualification output includes four standalone installer files, the bootstrap archive and manifest, nine application archives and their inventory, four K3s assets, 23 external archives and their inventory, and both Ubuntu package archive/inventory pairs (48 files total). The tools verify the local tag and exact source, then build isolated snapshots; they need no remote tag or published release. Output directories cannot replace an earlier packaging run. Keep command logs and manifests with the release handoff.

        Transfer the unchanged output files to the authenticated browser host if needed and compare the filename/size set. Edit the saved draft, attach all 48 files with their original names, wait for every upload to finish, and save the draft again. Require GitHub's uploaded sizes and SHA256 digests to match the retained canonical producer proofs, and inspect the manifests' repository, release, full source SHA and platform. Rehash transferred files when evidence is missing or conflicts; existing matching producer and uploaded hashes need no redundant full local rehash. Recheck the exact draft target and **Pre-release** status before publication. Keep **Latest** disabled. Local packaging and asset upload do not themselves publish or qualify the release.

    Publish only after draft metadata, complete packaging and uploaded assets pass inspection:

    ```sh
    # Publication locks tag and assets. Qualification must never become Latest.
    gh release edit "${RELEASE}" --repo "${REPOSITORY}" \
      --draft=false --prerelease --latest=false
    gh api "repos/${REPOSITORY}/releases/tags/${RELEASE}" \
      --jq '{tag_name,draft,prerelease,immutable}'
    # Must retain the same stable release ID/tag recorded before publication.
    gh api "repos/${REPOSITORY}/releases/latest" --jq '{id,tag_name}'
    ```

    For the UI path, use **Publish release** only after the same checks. Verify the published tag resolves to the approved full SHA. Expected final values are exact tag, `draft: false`, `prerelease: true`, and `immutable: true`, with no **Latest** designation. The latest-release endpoint must return its original stable ID/tag, or remain 404 if no stable release existed. Cluster Management then lists candidate only when it is same or newer than pinned baseline, descends from pinned commit, and passes release-manifest compatibility checks.

    ??? note "Older qualification source"
        Source predating central SSH packaging can still use the existing source-only rolling-update qualification path. Omit the packaging commands for that source; it cannot supply the node bootstrap required by SSH onboarding. Never substitute a bundle from another source commit.

    Deploy through **Admin > Cluster Management > Updates > Qualification Engine Version**. Qualification action updates whole cluster one node at time, requires `DEPLOY QUALIFICATION`, preserves unsupported warning, and defers contract-phase schema finalization until stable promotion.

    If candidate fails, merge correction and publish next candidate number from corrected commit. Never retag failed candidate.

    ### Stable packaging commands

    After independent acceptance, authorized merge and separate stable approval, use the verified main revision. Build stable assets with stable metadata even if the source tree matches an RC. Never relabel the prerelease. Packaging workflow must exist on default branch because GitHub accepts manual `workflow_dispatch` only from workflow present there.

    ```sh
    REPOSITORY="bunny-lab-io/Borealis"
    RELEASE="YYYY.MM.REVISION"
    SOURCE_SHA="<approved tested main commit SHA>"

    git fetch origin main --tags
    git cat-file -e "${SOURCE_SHA}^{commit}"
    git merge-base --is-ancestor "${SOURCE_SHA}" origin/main
    git tag -a "${RELEASE}" "${SOURCE_SHA}" -m "Borealis ${RELEASE}"
    git push origin "refs/tags/${RELEASE}"

    gh release create "${RELEASE}" --repo "${REPOSITORY}" \
      --verify-tag --draft --target "$SOURCE_SHA" \
      --title "${RELEASE}" --generate-notes

    # Maintainer check above verifies setting. Workflow checks draft and exact tag.
    gh workflow run publish-engine-release-assets.yml \
      --repo "${REPOSITORY}" --ref main -f "release=${RELEASE}"
    gh run list --repo "${REPOSITORY}" \
      --workflow publish-engine-release-assets.yml \
      --event workflow_dispatch --limit 5
    ```

    Wait for matching workflow run to pass. Current-source draft must contain these generated assets:

    - `Install-Engine.sh`
    - `Engine.sh`
    - `borealis-engine-install-manifest.json`
    - `SHA256SUMS`
    - `borealis-node-bootstrap-linux-amd64.tar.gz`
    - `borealis-node-bootstrap-linux-amd64.json`
    - `borealis-node-images-linux-amd64.json`
    - Nine `borealis-node-image-<service>-linux-amd64.oci.tar` production images
    - `borealis-node-k3s-linux-amd64` binary
    - `borealis-node-k3s-install.sh` pinned installer input (not automatically executed)
    - `borealis-node-k3s-images-linux-amd64.tar` bundled K3s images
    - `borealis-node-k3s-linux-amd64.json` input identity and measured image demand
    - Twenty-three `borealis-node-external-<image>-linux-amd64.oci.tar` pinned dependency images
    - `borealis-node-external-images-linux-amd64.json` authenticated external image inventory and measured layer expansion
    - `borealis-node-host-packages-ubuntu-<suite>-linux-amd64.tar` frozen host dependencies for each packaged suite
    - `borealis-node-host-packages-ubuntu-<suite>-linux-amd64.json` corresponding package inventory and source identity

    Inspect GitHub digests, download assets, verify installer checksums, and confirm manifests bind repository, release name, source SHA, platform, asset URLs, sizes, and hashes. The node bootstrap manifest records its archive and node-manager hashes separately from installer `SHA256SUMS`. Older source without the node packager retains the four-file standalone installer bundle; it cannot supply SSH onboarding assets.

    ```sh
    gh api "repos/${REPOSITORY}/releases/tags/${RELEASE}" \
      --jq '.assets[] | [.name, .size, .digest] | @tsv'

    RELEASE_ASSETS="$(mktemp -d)"
    gh release download "${RELEASE}" --repo "${REPOSITORY}" \
      --dir "${RELEASE_ASSETS}"
    (cd "${RELEASE_ASSETS}" && sha256sum --check SHA256SUMS)
    python3 -m json.tool \
      "${RELEASE_ASSETS}/borealis-engine-install-manifest.json"
    ```

    Publish only after workflow and asset inspection pass:

    ```sh
    gh release edit "${RELEASE}" --repo "${REPOSITORY}" \
      --draft=false --latest
    gh release verify "$RELEASE" --repo "$REPOSITORY"
    test "$(gh api "repos/$REPOSITORY/releases/latest" --jq .tag_name)" = "$RELEASE"
    gh api "repos/${REPOSITORY}/releases/tags/${RELEASE}" \
      --jq '{tag_name,draft,prerelease,immutable,assets:[.assets[]|{name,size,digest}]}'
    ```

    Expected final values are exact tag, `draft: false`, `prerelease: false`, `immutable: true`, and all expected assets with `sha256:` digests. Stable `Install-Engine.sh` rejects release when any identity, immutability, digest, manifest, platform, size, URL, or tag-to-commit check fails.

    After publication, validate exact release on fresh host using [Deploying Engine](deploying-the-engine.md). Promote qualification cluster through stable whole-cluster action even when stable and qualification tags resolve to same commit; promotion records supported channel and completes pending schema contract phase.

    ### Diagnose packaging failures

    Before publication, draft and its assets remain editable. Fix packaging workflow or discard incorrect draft before publishing. Never publish partially packaged stable release.

    After publication:

    - Failed qualification candidate: publish next `-rc.N` from corrected descendant commit.
    - Focused stable correction: publish next `.HOTFIX` from corrected descendant commit.
    - Normal release correction: publish next monthly revision.
    - Incorrect release notes: edit notes or title without changing tag, assets, or channel.

    If a qualification container reports `Permission denied` on its entrypoint, inspect the file in the published image using the workload's runtime UID. An interpreter must be able to read its script as well as traverse the parent directories. Keep the runtime UID and publish corrected image assets under the next candidate tag.

    A successful Cluster Management rolling update confirms the selected source revision. During a qualification that requires the published images, compare the running API, controller and frontend image digests and the installed node-manager checksum with the release inventories before confirming new hosts. The standard rolling update can build images locally from the same source.

    Do not use deletion as version rollback. Clusters reject older or unrelated targets and stable installer requires exact named release.

    ### Related documentation

    - [Security Policy](https://github.com/bunny-lab-io/Borealis/blob/main/SECURITY.md)
    - [Deploying Engine](deploying-the-engine.md)
    - [Updating Engine](updating-the-engine.md)
    - [Managing Engine Clusters](managing-engine-clusters.md)
    - [Security Whitepaper](../Reference/security-whitepaper.md)
    - [Testing and Regression History](../Reference/testing-regressions.md)

    ### Source map

    - `.github/workflows/publish-engine-release-assets.yml` requires a matching draft for direct release upload. Prepare-only RC packaging uses a local tag bound to the requested workflow SHA. Stable source retains installer packaging; source containing the node packager also builds SSH bootstrap assets. Current qualification packaging includes the verified standalone installer and requires the node packager. GitHub's workflow token cannot query immutable-release setting because endpoint requires repository Administration permission; maintainer performs that check before dispatch. Qualification from a reviewed unmerged PR dispatches the existing workflow at its exact release tag before publication.
    - `Tests/tools/build_engine_release_assets.py` copies exact tag's `Install-Engine.sh` and `Engine.sh`, writes installer manifest, and generates `SHA256SUMS`.
    - `Tests/tools/build_node_host_package_assets.py` packages the reviewed AMD64 base/Docker dependency closures from the exact tag’s `internal/clusterbootstrap/host_packages.lock.json` (24.04) and `host_packages.resolute.lock.json` (26.04). It acquires only locked HTTPS URLs or reuses supplied inert archives, checks every size/hash, and emits a deterministic package tar plus source/release-bound inventory through the existing draft-release workflow. Versions are never selected during packaging. Pin updates require authenticated repository metadata, native package metadata and phase evidence; the initial pins match signed Ubuntu/Docker indexes and retained native measurements. The shared Go reader accepts only the compiled plan for the declared suite and verifies every archive member. Content bytes/entries exclude transient, generated and service-start state; these assets alone cannot approve storage or install a host. Other approved Ubuntu variants remain pending corresponding plans/evidence, not removed from support. The existing native host action consumes these assets through its guarded package transport; complete storage readiness remains unavailable until generated, transient and service-start demand is bound.
    - `Tests/tools/build_node_bootstrap_assets.py` verifies the local tag resolves to the requested full SHA, makes a separate shallow Git clone through Git's protocol, and builds that clone's node manager using Go1.25.12 with Linux/AMD64, CGO disabled, readonly modules and trimmed build paths. Bundle contains clean `source/`, `bin/borealis-node-manager` and `identity.json`; the outer manifest binds archive hash/size and inner source-tree/binary identity. No operator runtime, untracked file, local Git configuration, credential helper, historical revision or working-tree edit is included. Current contract rejects tracked symlinks/submodules before checkout/build. Normalized archive metadata and zero-stat Git index make repeated packaging reproducible. Existing assets are never overwritten; compressed bundle limit256MiB. SBOM records compiler/runtime use.
    - `Tests/tools/build_node_image_assets.py` builds all nine production roles from a separate exact-tag checkout using a private Buildx docker-container builder. It neither selects the operator's builder nor prunes operator Docker state. Linux/AMD64 OCI exports disable attestations, use gzip layers and carry exact source/service labels. Normalization changes only outer tar metadata and import-reference annotations; manifest/config/layer blobs retain their hashes. Existing output directories are never overwritten. Failed builds remove their own output and builder; the inventory is written only after all images pass the source-built node-manager verifier.
    - `Tests/tools/node_external_image_inputs.py` selects23 external Linux/AMD64 image inputs from four manifests authenticated by `dependencies.lock`, plus source-pinned kube-vip, snapshot-controller and probe helper. Selection reads executable Pod/init-container fields, Longhorn's six image arguments and six CSI image environment variables, cert-manager's ACME solver argument and system-upgrade-controller's kubectl ConfigMap value. CRD schemas and shell URLs are not image references. Missing indirect inputs, unreviewed image flags/environment, unexpected image counts and foreign registries fail closed. CNPG's actual PostgreSQL runtime remains a separate guarded source digest; K3s version-upgrade images belong to that separate operation.
    - `Tests/tools/resolve_node_external_images.py` is an explicit maintainer pin-update tool. Supply the source checkout, a directory containing the four checksum-verified dependency manifests, and a new output path. It uses existing Docker Buildx with empty private Docker configuration, public registry reads, bounded metadata,90second per-command deadlines and process-group cleanup. It hashes exact OCI/Docker index bytes, selects exactly one Linux/AMD64 descriptor, fetches that manifest by digest and verifies its exact hash/size. Unsupported platform variants, ambiguous JSON, foreign layer URLs, compression or sizes fail closed. No image layer is downloaded, imported or executed. Review generated pins before replacing `Data/Engine/Containers/api-backend/internal/clusterbootstrap/external_images.lock.json`; never refresh tags automatically during release packaging. Offline policy tests bind checked-in pins to dependency versions/manifests and local helper source hashes.
    - `Tests/tools/build_node_external_assets.py` packages all23 external images from an isolated exact-tag checkout. `node_registry_download.py` reads public manifests/blobs by reviewed digest using the [OCI Distribution API](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md). Fixed registry/token origins, bounded anonymous pull tokens, HTTPS verification, explicit CDN destinations (including Docker's [documented CloudFront origin](https://docs.docker.com/desktop/setup/allow-list/) and Kubernetes' [registry CDN](https://github.com/kubernetes/k8s.io/tree/main/infra/fastly/terraform/cdn.registry.k8s.io)), redirect credential stripping, byte/hash checks and deadlines apply. Operator credentials, Docker helpers, proxies and image execution are not used. Cache is private to one run; reused bytes are rehashed. Failed runs remove only their own new output. Tags are never re-resolved.
    - External OCI archives preserve the exact upstream multi-platform index and materialize only its reviewed Linux/AMD64 child. The source-built node-manager `external-image-proof` independently authenticates the index, selected manifest, config, every blob and expanded DiffID; counts expanded tar bytes/entries using the shared layer scanner; rejects foreign included blobs, missing selected blobs, unexpected aliases, paths, special files, duplicate entries, compression tails and malformed metadata. Other-platform descriptors may remain unmaterialized. No extraction, import or execution occurs. The compiled pin source is shared with the producer; application-specific Borealis labels are not required on third-party images. `ExternalImagePins` decodes and sorts the embedded immutable lockfile once per process, then returns caller-owned scalar records. Caller mutation cannot alter compiled trust data. This cache contains no live source/registry/authority evidence; those observations and validation gates remain fresh.
    - `internal/clusterbootstrap/external_inventory.go` validates complete, sorted version1 inventories against exact repository/release/source and all23 compiled pins. It checks layer identities/counts and reconstructs unique content bytes/entries; returned projections own their data. Packaging emits this inventory alongside archives, and the draft-only workflow uploads both. These measured artifacts do not grant readiness: guarded delivery and actual source-image/override observation remain S01 work. PostgreSQL is separate and source-specific; native acquisition below consumes the runtime digest from source broker response9, never the operator or Borealis postgres-db image. OS packages, generated host files, runtime growth and aggregate workload fit remain separate requirements.
    - `internal/clusterbootstrap/postgres_registry.go` and `postgres_image.go` acquire the source-specific PostgreSQL image separately from release assets. Only canonical `ghcr.io/cloudnative-pg/postgresql@sha256:<64 lowercase hex>` is accepted; a tag, foreign repository, zero digest or supplied URL cannot initiate IO. Fixed anonymous GHCR pull scope, system TLS verification, no proxy/cookie/helper, explicit GHCR/CDN redirects and credential stripping apply. Token metadata is bounded32KiB; root/index/manifest/config metadata1MiB; each GET has a five-minute bound within the ten-minute acquisition scope. Errors suppress registry bodies, tokens and signed URLs.
    - PostgreSQL acquisition preserves the observed root digest, accepting either an OCI/Docker index with exactly one Linux/AMD64 child or a directly observed platform manifest. Digest/length authentication covers all selected metadata and blobs. Native archive verification independently repeats the complete chain, platform/config/DiffID checks and expanded layer measurements under existing2GiB archive,32GiB expansion and one-million-entry limits. `ExternalImageProof.index_digest` is empty for a directly observed platform manifest. Static external images still require all compiled pins; the dynamic path cannot replace them.
    - Acquisition owns fresh0700 scratch and0600 files, removes temporary blobs after assembling/verifying the inert OCI archive, and removes the entire owned scratch on failure. The opaque `PostgresImage` exposes cloned measured metadata and reuses guarded transfer/cleanup; no path, import or admission grant escapes. Reserved preparation takes its resolved digest from the same frozen source-broker reader used by all later input checks, stages it beside application/external archives, refreshes static publication after acquisition and closes all inputs after consumption. No DB handle remains borrowed across downloads. Preparation dispatch and target import remain gated. Before bulk config/layer downloads, acquisition authenticates the complete descriptor set and physically allocates every destination blob and the exact padded OCI archive with Linux `fallocate`. Reservations are the eventual files, so another acquisition cannot spend the same blocks; no sparse or non-Linux fallback exists. Allocation/space/quota failures, cancellation or authority loss remove only owned scratch. Small bounded root/manifest reads precede bulk reservation. Every fetch is independently size-limited and SHA256-checked before its bytes can select further inputs. Native verification must reproduce reserved archive size and unique content totals. Temporary blob reservations are removed only after verification; the archive remains owned through consumption. This reserves PostgreSQL file blocks/inodes only, not OS metadata/runtime headroom or other preparation inputs.
    - `PostgresImage.StorageDemand` requires the still-owned archive, rehashes bytes under fresh caller checks and serializes with cleanup; a copied `Proof()` cannot supply this capability. Reserved preparation merges its incoming archive and two retained archives/content/expanded-layer demand with application/K3s/external target demand, while reporting acquisition-worker peak content-plus-archive bytes and entries separately. Repeated layers receive no expansion discount. Existing target filesystem budgeter adds allocation/inode reserves and aggregates shared paths; PGDATA remains separate volume demand. The same frozen broker reader checks original source/cohort before and after consumption, and the archive is rechecked after the consumer. These remain conditional budgets. The read-only qualification worker now acquires the same inert source-bound archive under its joined inspection scope, remeasures before and after target capacity checks, and releases owned scratch before success. Failed acquisition, source/authority drift, changed measurement or cleanup failure blocks the check; complete image capacity and mutation authority are not granted. Combined worker/target filesystem fit, OS/runtime/workload headroom and write-boundary space checks remain required before readiness; current per-set reservation and composed scratch totals are described below.
    - `Tests/tools/build_node_k3s_assets.py` uses its own exact-tag checkout, requires `release-manifest.json` to match the embedded `internal/clusterbootstrap/k3s_inputs.lock.json`, and downloads only the pinned public K3s binary, uncompressed airgap archive and version-matched installer script. Installer bytes come from the pinned version source with an independent checksum; mutable `get.k3s.io` content is not a packaging input. Exact sizes/SHA256 values come from reviewed source, not current upstream metadata. Only one HTTPS GitHub release-asset redirect is allowed; requests carry no credentials and failures suppress signed URLs. The source-built helper scans the archive before writing the inventory; output is never overwritten and failed packaging removes only its newly created output. K3s is never executed or imported. Workflow uploads all four inputs to the unpublished draft alongside application assets.
    - `k3s_inputs.go` hashes the complete pinned archive and every content blob, checks the complete eight-image set and Linux/AMD64 configs, then measures each gzip layer against its DiffID. Repeated layers receive no expansion/entry discount. Exact archive authentication also binds the upstream OCI indexes and their selected platform. This parser is specific to the source-pinned K3s archive, not a general multi-platform importer. Shared layer validation accepts explicit `./` prefixes, canonicalizes them before duplicate checks and still rejects traversal, special/sparse members and concatenated gzip. Baseline upgrades must update reviewed input pins and prove the new archive; changing only a version string cannot pass.
    - K3s inventory version2 additionally binds the embedded runtime payload. The reviewed binary lock records its exact zstd frame offset/size/hash and expanded tar hash/bytes/file bytes/entry/CNI-link counts. Packaging verifies the complete binary first, copies only that authenticated frame into private scratch, decodes with `zstd` under memory/output/time bounds, hashes all expanded bytes and scans tar entries without extraction or execution. Links stay inert and must resolve within the payload root. Failed/expired decoder processes are killed and joined. This avoids accidentally reusing an installed K3s runtime: the upstream launcher may fall back to its default data directory even when a different data directory was requested. Frame identity and extraction behavior follow the pinned [packaging script](https://github.com/k3s-io/k3s/blob/v1.36.3%2Bk3s1/scripts/package-cli) and [launcher](https://github.com/k3s-io/k3s/blob/v1.36.3%2Bk3s1/cmd/k3s/main.go). Any binary/payload change requires reviewed pins and remeasurement, not a guessed expansion ratio. The same lock separately pins `server_executable` to the exact `bin/k3s` tar member (size223143160, SHA256 `0d09dd62a17a42ddde4ffc2ac68547a574fdc3fb9e6b371e8c1865fd277f4455`); measurement rejects missing, linked, differently sized or changed member bytes. This supports native running-executable verification because the launcher execs the embedded server. The member remains part of existing payload totals; inventory version2, asset identities and calculated demand do not change. Re-derive this member pin from the authenticated payload when reviewing a K3s upgrade, never from an installed host.
    - `cluster_ssh_external_images.go` resolves the complete23-image asset set and small inventory from the exact immutable publication, compares every archive size/hash and refreshes publication identities around existing source/cohort capacity scope. Conditional demand includes incoming archives, two retained archive generations, unique content within each image and every expanded layer, with no cross-image deduplication credit. Shared filesystem budgets add byte and inode reserves together with application and K3s demands. Missing assets, tampered inventories, moved tags, asset drift or cancellation stop the scope. Source-specific PostgreSQL, actual external overrides, host files and workload fit remain required before readiness. Resolution downloads metadata only. Reserved preparation now stages all23 archives through `StageExternalImages` in private0700 scratch with0600 files, exact size/hash and independent native index/manifest/config/layer measurement. Source/cohort/claim checks bracket each archive; publication identity is refreshed around staging and consumption. `ExternalImageSet.WriteArchive` rehashes before emission and during transfer, checks inode/size/mtime and final authority, and serializes transfer with cleanup. Errors remove only owned scratch; the receiver must keep even complete transferred bytes inert until independent verification and authority checks succeed. Opener/writer transports must honor cancellation and join their IO. The production preparation worker borrows these owned sets for supervised target transfer and import; original readiness, claim, journal and admission gates remain required.
    - `image_stage_reserve.go` and `image_reserve_linux.go` now reserve every application/external archive destination in each complete set before that set's first bulk fetch. Allocation uses measured archive sizes, real Linux `fallocate`, exclusive0600 files and held descriptors under new0700 scratch. Unsupported allocation, quota/space failure, cancellation or original-authority loss blocks downloads and removes only owned scratch. Named path/inode/size/mode checks before and after receive reject replaced reservations; full hashes and native remeasurement still apply. Descriptors close before set export or failure cleanup. PostgreSQL uses the same allocation primitive with its existing descriptor/content/archive reservation contract. There is no sparse or non-Linux fallback. Each set is reserved sequentially while prior preparation inputs remain owned; this is not a single advance reservation of every future preparation phase or proof of OS/runtime headroom.
    - `scratch_capacity.go` checks the held worker filesystem before each application/external set, PostgreSQL bulk reservation, compressed bootstrap body and authenticated expanded-tree extraction. Linux `fstatfs` supplies currently available bytes/inodes and allocation units; remaining logical bytes plus one allocation unit per new entry must fit with spare bytes/inodes. Already-owned archives/metadata consume current availability and are not charged twice. Invalid/missing inode evidence, read-only storage, overflow or insufficient space blocks staging; no fixed host minimum. Subsequent real file allocation still catches quotas and competing writes. These phase-local checks do not reserve all future phases or establish runtime growth/headroom; the full preparation projection remains separate.
    - `PreparationInputs.StorageDemand` measures the still-owned authenticated bootstrap archive plus declared extracted file bytes and every directory/file entry, rechecking actual bundle/source/authority before and after measurement. `cluster_ssh_worker_capacity.go` composes that demand with all nine application archives,23 external archives, retained K3s inputs, the host-package tar and owned directories, and PostgreSQL acquisition's content-plus-archive peak. Reserved preparation passes `WorkerScratchBytes`/`WorkerScratchEntries` to its synchronous consumer, then remeasures bootstrap and PostgreSQL inputs before accepting completion. These per-attempt logical totals stay separate from target generations, expanded image layers and PGDATA; no deduplication or guessed host minimum. Reserved preparation stages K3s and host-package bytes under the same owned scope. Before each target's first native preparation dispatch, the claimed worker checks its target demand against fresh persistent filesystem evidence and joins observation cleanup. This remains separate from complete preclaim storage readiness and runtime headroom; see [Managing Engine Clusters](managing-engine-clusters.md#immutable-artifacts-before-preparation-approval).
    - `cluster_ssh_k3s.go` resolves the four immutable Borealis release assets, compares binary/archive identities with compiled pins and reads only the small inventory during qualification. Fresh source baseline, publication identities and all target claims bracket capacity observation. K3s demands include incoming inputs, two retained binary/archive generations, content blobs, measured expanded image entries and two embedded-runtime generations with additional data/current/previous/lock/CNI entries; paths sharing a filesystem share one budget. The inventory remains conditional: installer-generated host files, OS packages, actual external overrides, PostgreSQL, runtime growth and remaining metadata reserves are not yet complete. The preparation source scope stages K3s bytes and the supervised native worker delivers them through existing journaled installation and startup phases. Those phases retain original source, claim, readiness and admission gates. The fixed installer follows K3s's [offline installation contract](https://docs.k3s.io/installation/airgap), with these independently pinned installer bytes and existing controller authority. Merely packaging the script does not authorize executing it or starting/enabling K3s.
    - `internal/clusterbootstrap/image_archive.go` scans without extraction or execution. It checks every outer byte, blob digest/length, config platform/source/role, image reference, layer DiffID and measured compressed/expanded/file/entry counts. Limits are2GiB minus one byte per archive,32GiB expanded tar and one million entries per image,128layers and512KiB inventory. Unsupported OCI forms, duplicate/case-aliased JSON, invalid UTF-8, extra blobs, unsafe paths, special/sparse layers and concatenated gzip fail. Container symlinks remain inert archive data. `image_inventory.go` requires the exact sorted nine-role set and compares all measured fields after download.
    - `cluster_ssh_images.go` resolves fresh immutable publication and asset identities, downloads the small inventory before capacity observation, and binds its measured application-image demand to original source/cohort checks. `image_stage.go` then stages a complete image generation in private scratch, hashes incoming streams and independently measures archives. Failed sets are removed; export rehashes bytes before and during synchronous transfer, brackets it with authority checks and exposes no paths. The preparation-source scope retains joined lease cancellation and owns cleanup. The source acquisition code imports no archive; target receivers verify bytes before supervised native consumption. Application-image demand is conditional: OS packages, actual source-image overrides, PostgreSQL, remaining filesystem metadata/inode reserves and runtime reserves still require complete evidence before readiness.
    - `Tests/tools/retain_engine_release.py --release TAG --source-sha COMMIT --references DIR` resolves an immutable GitHub publication and verifies its tag. It streams missing assets into the bounded Engine object store and atomically publishes a reference directory after all assets match their published digests. Optionally pass `--local-assets DIR` for already downloaded bytes. Reusing a release still checks current publication authority. Keep the authenticated acquisition process separate from compilation and expose only read-only retained assets to build workers. Use a provisioned filesystem that reports available bytes and inodes and supports hard links.
    - The authenticated preparation release broker can serve pre-acquired bytes from a privately provisioned read-only object directory (`BOREALIS_ENGINE_VERIFIED_OBJECTS`). Select a single published asset using its independently verified SHA-256 and size. The host-side `Tests/tools/node_artifact_cache.py --artifact FILE --sha256 DIGEST --bytes SIZE --reference-directory DIR` command retains it under the configured build cache budgets. Keep the reference directory private and on the cache filesystem. A reference holds the bytes across ordinary cache eviction. Pin active, staged and recovery artifacts for their entire lifetimes. Mount only the inert object directory read-only to the API runtime with sufficient read access. The broker authenticates the operation and release before every transfer and withholds the final encrypted block on content mismatch. Missing objects use the established GitHub path. This optional read path has no effect on credentials, claims or release eligibility.
    - `cluster_ssh_bootstrap.go` refreshes published immutable GitHub release/channel/tag/source identity independently of picker cache. It requires unique uploaded manifest/archive asset IDs, exact repository URLs, positive bounded sizes and GitHub SHA256 digests. Strict metadata rejects duplicate keys, case aliases and null authorization fields; strict manifests additionally reject unknown/missing fields, invalid UTF-8 and trailing JSON. Qualification requires explicit operation opt-in. Release compatibility/ancestry and controller authority remain caller requirements.
    - [GitHub release asset API](https://docs.github.com/en/rest/releases/assets) returns binary200 or302. Bootstrap downloads use authenticated API asset IDs, then at most one fresh unauthenticated request to the exact HTTPS `release-assets.githubusercontent.com/github-production-release-asset/` destination. No Authorization, cookie or Referer reaches CDN; signed URL and remote error text stay out of diagnostics. Redirects from metadata endpoints, second asset redirects, content encoding, changed Content-Length, sizes or digests fail closed. Existing API-base override remains trusted deployment/test configuration; manifest URLs never choose download authority.
    - `internal/clusterbootstrap` hashes compressed input before scanning. It bounds manifests16KiB, archive256MiB, expansion1GiB and entries20000, rejects links/special files, unsafe paths, duplicates, unsupported Git metadata, gzip concatenation/trailing bytes and checksum errors. Complete scan verifies inner identity and node-manager digest before any extraction. New private0700 scratch contains regular files only; failed scratch is removed and successful caller must close it after transfer. Bootstrap staging physically allocates the manifest-bound compressed archive before consuming its body, then allocates each authenticated nonempty extracted file before writing it. Empty files consume inodes only. HTTP opening precedes staging; this does not promise allocation before the request. Linux allocation/space/quota failure or cancellation removes only owned scratch; no sparse or non-Linux fallback. The authenticated scan supplies complete expanded-tree bytes and entries for a filesystem check before extraction; worker runtime headroom remains separate.
    - `image_transfer.go` frames one bounded inventory, its nine exact-length archives and an inventory-digest trailer. The target independently verifies the expected release and every archive into fresh private scratch; interrupted sets never reach the consumer. It leaves later protocol frames unread. Transport owns cancellation of blocked IO and must retain host-key/lease supervision. `RuntimeManifest` emits existing schema1 services with digest-pinned workload references and a separate release-tag archive reference; the legacy hash field contains the image manifest digest, not a local-build cache key.
    - `image_install_linux.go` publishes verified archives to the fixed K3s image directory and writes the existing node image manifest under a supervised `stage_images` journal intent. It requires recorded source, shared identity and host preparation, rejects joined hosts, uses owned non-symlink directories, fsyncs files/directories and never replaces existing names. It retains existing image generations. A failed partial publication remains outcome_unknown; a fresh executor may reconcile success only by reading all archive bytes and exact manifest after predecessor quiescence. This proves file publication, not containerd readiness. K3s's [native importer](https://github.com/k3s-io/k3s/blob/v1.36.3%2Bk3s1/pkg/agent/containerd/containerd.go) supplies pin/distribution labels and repository-digest aliases when loading archives. The production prejoin dispatcher uses the supervised journal phases for delivery, startup and native image verification. Original readiness and claimed storage checks precede effects; image publication alone cannot grant admission.
    - Source verification checks fixed Git config and exact HEAD/shallow boundaries before invoking trusted host Git with inherited `GIT_*` settings removed, hooks/fsmonitor disabled, network protocols disabled, bounded output and45second command deadlines. `fsck`, original tag, source tree and single commit must match; every tracked regular file/mode/blob is compared without executing source filters. ELF/Go build metadata must match LinuxAMD64/CGO0/Go1.25.12 and node-manager module path. Archive and source verification run under the download caller's five-minute context. Git already ships in API runtime; callers in other runtime images must supply it before enabling this path.
    - The packaging tool does not attest publication or authorize a host mutation. The controller and API executor now compose confirmed preparation, exact cohort claims and the native prejoin worker. Missing complete persistent-storage evidence still blocks production approval; packaging cannot bypass that gate or grant admission. See [Managing Engine Clusters](managing-engine-clusters.md#immutable-artifacts-before-preparation-approval) for current preparation boundaries.
    - `Install-Engine.sh` accepts only published, non-prerelease, immutable stable release and validates GitHub plus manifest identities before invoking `Engine.sh`.
    - `Data/Engine/release-manifest.json` controls cluster release compatibility independently from standalone installer manifest.
    - `Data/Engine/Containers/api-backend/cmd/api-backend/server_cluster.go` requires published `immutable: true` metadata and matching channel, resolves the tag once, reads the compatibility manifest through that full SHA, and verifies ancestry. Queue requests refresh publication metadata independently of the picker cache. Redirects, oversized or trailing JSON, unavailable metadata, and missing/mismatched manifests fail closed.
    - `cluster_release_identity.go`, `server_cluster_store.go`, and `cluster_controller.go` bind the verified manifest to durable K3s configuration, recheck configuration while queueing under the cluster-state lock, persist the proof for retries, and observe every active Kubernetes node before mutation. The node manager independently rejects moved tags against the recorded SHA.

    ### Immutable boundary

    GitHub locks tag and uploaded assets only when draft is published. Title, notes, latest flag, and pre-release flag remain editable at GitHub layer. Borealis adds stricter channel identity: stable tag must remain normal release and `-rc.N` tag must remain pre-release. Existing releases published before repository setting was enabled remain mutable because setting is prospective.

    GitHub immutable releases generate release attestation covering tag, commit SHA, and release assets. Borealis stable bootstrap also verifies GitHub asset digest metadata and deterministic installer manifest so runtime fails closed without depending on operator's local release inspection.
