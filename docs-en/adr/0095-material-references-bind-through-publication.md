# ADR 0095: A Key File the Database References Becomes a Requirement Once It Is Published; Before That It Is Pending Replication

Date: 2026-12-01 · Status: Accepted; step 1 implemented

## Background

Each of the three members of a control-plane cluster is a source of key files. A member lists a manifest from the database's references and its own data directory, sends the bytes to the other members, publishes the manifest pointer once a majority of members has acknowledged them, and then has the other members install the files at their consumer paths. Whether a member may open business is decided by its readiness proof, which checks every other source's published manifest in turn: this member holds those bytes, its consumer paths hold those bytes, and a majority of members holds them too. Each member also does two things periodically: a self-check that compares its current manifest with the one it published, and a full pass that lists the manifest again, copies and publishes.

Business is served by the member that holds the database leader. A model logo is written into `model-logos/` by the business handler on the leader, fetched from ModelScope or Hugging Face or uploaded by a user. After that the model row commits to the replicated database, and all three members see the reference at once. The logo's bytes enter the leader's own canonical store `material-replicas/`, and then the other members, only on the leader's next full pass (once every five intervals, five minutes by default).

The earlier rule treated every database reference as a requirement in force at once, so in that window every member reached a negative verdict (GWKS-609):

- A follower listing its manifest did not find the referenced logo (`lstat data/model-logos/<id>.jpg: no such file or directory`). The whole manifest was void, and both the self-check and the full pass closed the member on a verdict (`material_check_rejected`, `material_pass_rejected`).
- The leader's self-check assumed that every file in its current manifest already had a canonical copy and that the current manifest was byte for byte the published one. The new logo was not yet in `material-replicas/`; the self-check reported `model-logo material has no durable canonical bytes`, and the leader closed as well.

All three members closed, and signing in through the entry point returned 503.

The writer had problems of its own. A fetched logo was named after a hash of its URL and written in place with `os.WriteFile`. When the same URL served different content on a refresh, the bytes at an already published path were rewritten, and a scan could read a half-written file.

## Decision

1. **A reference is a requirement only once it is published.** A file the database references is pending replication until some source writes it into a published manifest (publishing needs acknowledgements from a majority of members). While this member has not received the file, listing the manifest leaves it out and records it as pending; that is not a negative verdict. Once the file is in some published manifest, this member missing it or holding other bytes is decided by the readiness proof, which closes the member as before; the proof already checks the consumer paths of every source's manifest. A path already listed in this member's own current published manifest is not pending: a source that lost a file it published gets a negative verdict while listing, and does not publish a manifest without it. While references stay pending, a full pass logs one Warn when that starts and then at most one every 5 minutes, with the count and one path, so a reference no source ever publishes shows in the log.

2. **A source's self-check takes only added or removed entries of a pending class as work for the next pass.** The self-check compares the current manifest with the one this member published. When the only difference is entries of a pending class that were added or removed (a new reference, a deleted reference), the self-check answers "the manifest changed since its publication". That does not close the member; the same round goes on to a full pass, which stores the new bytes in the canonical store, publishes again and installs them on the other members. Every file in the published manifest is still checked for its canonical copy, its index entry and its consumer path.

3. **These remain negative verdicts**: bytes missing or different at a published path; a digest mismatch; a reference that leaves its managed directory or goes through a symbolic link; something other than a regular file at the path; a file that cannot be read (permissions, for example); any difference in another class such as the master secret or member identity; a manifest whose source identity differs. Pending applies only when there is nothing at all at the referenced path; a dangling symbolic link does not count.

4. **The writer writes the bytes first and the reference second, and named bytes never change.** A logo is named after the SHA-256 of its content. It is written to a temporary file in the same directory and fsynced, published under that name with a hard link (which never replaces an existing file), and the directory fsynced, before the reference is committed. When a file of that name already exists with the same content it is neither written again nor replaced; when the file of that name holds other content (a torn earlier write, for example), a rename replaces it as a whole. Once a path is referenced its content never changes; other content is another path.

5. **The pending classes are introduced in steps.**
   - Step 1 (implemented): model logos (`model-logo`).
   - Step 2 (not implemented): offline images, benchmark inputs and details, catalog packages. These are also written by business first and referenced afterwards, and the same rule applies to them. They pass one more check, however: the receiver and the readiness proof require every reference in the database to appear in every source's manifest, so a reference newer than a source's publication gets a negative verdict there too. Step 2 has to change that check as well; until then, added or removed references of these classes are still treated as verdicts.

## Trade-offs

- **Copy to a majority before committing the reference, or this decision.** Copying first guarantees that a reference never precedes durable bytes, but the API request would then run a round of copying between members, taking seconds and depending on whether members are reachable, and the business handler would depend on the cluster engine. A logo is for display only, and a failed fetch already leaves it empty. This decision accepts a window in which the reference precedes durability on a majority: in that window the logo exists only on the member that wrote it. If that member loses its data directory before publishing, the reference stays pending for good and the console's logo returns 404; business is not affected.
- **Decide pending while listing the manifest, or in the readiness proof.** The readiness proof already checks the consumer paths of each source's published manifest, and deciding again while listing would only turn the normal window into a negative verdict. Listing therefore only leaves the file out, and the decision belongs to the readiness proof.

## Consequences

- Registering a model with a logo no longer closes members. Until the leader's next full pass the logo exists only on the leader. Business is served by the leader, so users see no difference; if a failover happens meanwhile, the logo endpoint on the new leader returns 404 until the pass completes.
- A source's self-check no longer closes the member for added or removed logos; other classes are unchanged.
- Existing logos named after a hash of their URL are not renamed. The first refresh after the upgrade writes a new file named by content even when the content did not change, the model row is changed to reference it, and the old file stays where it is; every later change of content adds one more file. These files are not cleaned up yet. Any later cleanup must not delete a file that is still listed in some source's current published manifest, or members close on missing published bytes; and since naming by content lets models with the same image share one file, it must also count references, so that deleting one model never deletes a logo another model still uses. A writer's temporary file left by a crash (`.logo-` followed by digits) is not a logo: the backup skips such files and the server removes them at startup.
- Until step 2 is implemented, running a benchmark, uploading an offline image or installing a catalog package in a cluster can still close members.

<!-- translation-source-sha256: 1a656013e2b655c32c787c1b0141b9178296f42289b54a1e91ad9fee236c5498 # ADR 0095: A Key File the Database References Becomes a Requirement Once It Is Published; Before That It Is Pending Replication -->
<!-- translation-source-sha256: 38e3b40c6707aa9c78f7ab01ddfd345c33de0eedc172b8c2978f5b873774988c ## Background -->
<!-- translation-source-sha256: 8077c4bfee90d816c9b419d4eef8fd79c005638f2e9c726324a89d5564ae9fe0 ## Decision -->
<!-- translation-source-sha256: a833e52955daccc0ec9e81a28eb970e70af3dff26220759f0ab236e87f2555e3 ## Trade-offs -->
<!-- translation-source-sha256: 4aad5d5b1539e0b18af9d84162f32edc21e680f3c5317ba407cd075e59883af9 ## Consequences -->
