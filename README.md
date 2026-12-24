![Logo](./img/dolt-dumbo-logo.png)

## What is DumboDB?

[MongoDB](https://github.com/mongodb/mongo) and [Git](https://git-scm.com/) had a baby, and it's named **Dumbo**. It's a document database with built-in version control, so you can track changes, branch, and merge just like you would with code  -- but for your data.

DumboDB leverages the power of the [Dolt](https://github.com/dolthub/dolt) storage engine. Dolt's [prolly trees](https://docs.dolthub.com/architecture/storage-engine/prolly-tree) enable efficient storage of data over time thanks to structural sharing between commits. This means you can have a rich history of changes without worrying about storage bloat. 

DumboDB is pre-1.0 software and not yet ready for production use -- come chat with us on our [Discord server](https://discord.gg/gqr7K4VNKe), where the developers hang out all day.

## Quick Start

The fastest way to try DumboDB is with Docker. This starts the server on port 27017 and persists your data to a `dumbodb-data` directory in your current working directory so it survives container restarts:

```bash
docker run -p 27017:27017 -v $(pwd)/dumbodb-data:/var/lib/dumbodb dolthub/dumbodb:latest
```

Then connect with `mongosh` [shell](https://www.mongodb.com/try/download/shell), or any [MongoDB driver](https://www.mongodb.com/docs/drivers/):

```bash
mongosh mongodb://localhost:27017
```

This connects you to the `test` database by default. You can specify a different database in the connection string if you like (e.g. `mongodb://localhost:27017/mydb`).

To pass flags (e.g. enable auto-commit or change the log level), append them after the image name. See the [Docker image guide](https://github.com/dolthub/dumbodb/blob/main/docker/README.md) for the full set of options.

### Other Install Methods

#### Build From Source
```bash
git clone https://github.com/dolthub/dumbodb
cd dumbodb
make build                             # Binary ends up here: .runtime/bin/dumbodb
cp .runtime/bin/dumbodb /usr/local/bin # or somewhere else in your $PATH
```

#### Released Binaries
We publish pre-built binaries for Linux, MacOS, and Windows on our [GitHub Releases page](https://github.com/dolthub/dumbodb/releases). Download the appropriate binary for your platform, put it somewhere in your `PATH`. The specifics will depend on your operating system, as they have protections against running arbitrary binaries from the internet, so please refer to your OS documentation for how to run downloaded binaries. We are working on getting signed binaries published to make this easier!

When running the binary directly, the required argument is `--data-dir`, which specifies the directory where your data will be stored. The directory must already exist; as with `mongod`, DumboDB refuses to start rather than create it.

```bash
$ mkdir -p /tmp/dumbodb-data
$ dumbodb --data-dir /tmp/dumbodb-data
```

## MongoDB Compatibility
DumboDB implements the MongoDB 8.0 wire protocol and is designed for high parity with core MongoDB operations. It functions as a drop-in replacement for [standard drivers](https://www.mongodb.com/docs/drivers/) and [`mongosh`](https://www.mongodb.com/docs/mongodb-shell/) in single-node environments.

Parity is verified against a specific MongoDB release: **MongoDB 8.0.28**. This is the version DumboDB advertises (e.g. via `buildInfo`) and the version the parity test suite runs against in CI. We bump this to a newer 8.0.x periodically.

### Parity
- BSON Engine: Full support for BSON type fidelity, including nested documents, arrays, and ObjectIDs.
- Query & Update: Supports complex MQL operators (e.g., $elemMatch, $all, $rename) and atomic array modifiers ($push, $pull, $bit).
- Aggregation Framework: Implementation of multi-stage pipelines including $match, $group, $unwind, and $lookup.
- Indexing: Support for secondary indexes on top-level and nested fields to ensure query performance.
- Transactions: Multi-document transactions (`startTransaction` / `commitTransaction` / `abortTransaction`) are supported in the default operating mode.
- Validation: Document validators (`$jsonSchema` and query-expression validators) are enforced on all write paths, honor `bypassDocumentValidation`, and are carried through branch merges.
- Authentication & Access Control: SCRAM authentication with role-based access control (RBAC), including built-in and custom roles, privilege grant/revoke, and role inheritance. As in MongoDB, access control is enabled with `--auth`; the first user is bootstrapped via the localhost exception (create a user with the `root` role from a local connection), after which all connections must authenticate. X.509 client certificate authentication is also supported: create the user in `$external` named by its certificate's RFC 2253 subject, then connect with `--authenticationMechanism MONGODB-X509` and no password.
- TLS: `--tlsMode` supports `disabled`, `allowTLS`, `preferTLS`, and `requireTLS`. For inbound connections, `allowTLS` and `preferTLS` accept plaintext and TLS on the same port, while `requireTLS` rejects plaintext. The `--tlsCertificateKeyFile`, `--tlsCertificateKeyFilePassword`, `--tlsCAFile`, `--tlsCRLFile`, `--tlsDisabledProtocols`, and `--tlsAllowConnectionsWithoutCertificates` options are supported. Encrypted PKCS#8 private keys are accepted; legacy encrypted PEM keys are rejected with conversion guidance. As in MongoDB 8.0, TLS requires a chain of trust, so `--tlsCAFile` is mandatory and client certificates are then verified unless you pass `--tlsAllowConnectionsWithoutCertificates`. Certificate material is validated when the server starts rather than on the first connection. Unsupported `--tls*` options [mongod](https://www.mongodb.com/docs/manual/reference/program/mongod/) accepts are rejected at startup with a message naming the option, so a setting DumboDB does not implement is never silently ignored.

### Limitations & Scope
- Replica Sets: DumboDB can join a MongoDB replica set as a non-voting peer. General replica-set functionality and sharding remain out of scope. An authenticated replica set uses `--auth --keyFile <path>`. With `preferTLS` or `requireTLS`, replication uses TLS; `--tlsClusterFile`, `--tlsClusterPassword`, and `--tlsClusterCAFile` may override the general certificate settings for member connections. X.509 cluster authentication is not supported.
- Ecosystem Features: Proprietary features specific to [MongoDB Atlas](https://www.mongodb.com/lp/cloud/atlas/try3) (e.g., Search Indexes, Serverless Triggers) are not supported. Support not planned.
- Capped Collections: Fixed-size collections (`capped: true`) and their oldest-first eviction are not supported; creating one is rejected with an error. Not clear if there is any place for this feature in a version-controlled database. Support not planned.
- Expiration (TTL): `expireAfterSeconds` is not supported; specifying it on a collection or index is rejected with an error rather than silently accepted. Support not planned.
- Clustered Collections: every collection is stored clustered by `_id`, as a MongoDB collection created with `clusteredIndex: {key: {_id: 1}, unique: true}` is, and `listCollections` and `listIndexes` report it that way. The `clusteredIndex` option is validated as in MongoDB and otherwise has no effect. Behavior that follows from clustering:
  - A query without a sort, and `$natural` order, return documents in `_id` order rather than insertion order. With the default ObjectId `_id`s that is close to insertion order.
  - `_id` equality, ranges and sorts read the collection directly (`CLUSTERED_IXSCAN` in explain).
  - Secondary index entries carry the encoded `_id`, so large `_id`s (long strings, embedded documents) make secondary indexes larger.
  - `mongodump` of a DumboDB database restored into MongoDB creates clustered collections.
- Key Size: an encoded key may be at most 1024 bytes: an `_id`, or an index entry (its indexed values plus the `_id`). A longer key is refused with a `KeyTooLong` (17280) error. MongoDB accepts much larger keys (up to 8MB for a clustered `_id`). The limit applies to the encoded size, which can exceed the value's own size:
  - Strings carry a terminator, and each NUL byte inside one takes two bytes, so a 1023-character ASCII `_id` encodes to 1025 bytes.
  - An index with a collation stores each string's collation sort key, which can be longer than the string; at strength 3, each 'e-acute' character (2 bytes of UTF-8) takes about 3 bytes of key.
  - A hashed index stores the value itself rather than a 64-bit hash, so a long string on a hashed field is subject to the limit.
  - A text index stores each word, so a single word longer than the limit is refused.
  - When replicating from MongoDB, a source document with a longer key stops replication with a `key_too_long` failure that names its namespace.
  - A data directory written by a version with a different limit (earlier versions allowed 4096 bytes) is refused at startup or on first use; recreate it.
- Query Plans: when an `$or` uses several indexes, DumboDB runs their scans in index name order; MongoDB uses index creation order, which DumboDB does not record. Results are the same; only the order of unsorted results and explain output differ. The exception is a `MinKey` or `MaxKey` bound (`{a: {$gte: MinKey}}`) on a field with both a sparse index and a plain one: a sparse index leaves out the documents without the field, which match that bound, so results depend on the index used. When MongoDB's trial of the two ends in a tie, it uses the one created first and DumboDB the first by name.
- Geo points stored as documents: MongoDB reads a legacy point stored as an embedded document from its first two fields, x then y, whatever their names (`{lng: 10, lat: 1}` is (10, 1), and `{lat: 1, lng: 10}` is (1, 10)). DumboDB stores every document with sorted keys, which loses that order, so it does not treat a stored embedded document as a point: `$near`, `$geoWithin` and geo indexes skip it. Store points as `[x, y]` arrays or GeoJSON, which work as in MongoDB.
- RecordIds: `showRecordId()` and `$recordId` return MongoDB's KeyString bytes for the `_id`, except for a Decimal128 `_id` below 2^-255 that is not exactly a double, whose last bytes can differ (see [mongodb-keystring.md](docs/reference/mongodb-keystring.md#known-deviation-small-decimals)). Order and uniqueness are unaffected.
- Reserved System Databases: the `config` and `local` databases carry special MongoDB semantics that DumboDB does not implement, so creating them is rejected with an error. DumboDB uses the `admin` database to store users and roles, but it is not at full parity with MongoDB's `admin` database.

If you are needing missing features, please file an [issue](https://github.com/dolthub/dumbodb/issues), or join our [Discord server](https://discord.gg/gqr7K4VNKe) to start a conversation with us. We'd love your feedback!

## Version Control Features
DumboDB's version control features are exposed via a set of custom commands (e.g. `dumboCommit`, `dumboMerge`, etc.) that you can run from any MongoDB client. These commands allow you to commit changes, create branches, merge branches, view commit history, and more.

| Command | Description |
|---------|-------------|
| [`dumboCommit`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbocommit) | Commit the current working set with a message and author |
| [`dumboBranch`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbobranch) | Create or delete a branch |
| [`dumboBranchStatus`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbobranchstatus) | Report how many commits each target refspec is ahead and behind a base refspec |
| [`dumboMerge`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbomerge) | Merge a source branch into the current branch |
| [`dumboCherryPick`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbocherrypick) | Apply one commit's diff onto the current branch |
| [`dumboRebase`](https://github.com/dolthub/dumbodb/wiki/Commands#dumborebase) | Reapply branch commits onto another branch tip, rewriting history |
| [`dumboLog`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbolog) | Return commit history for the current branch |
| [`dumboStatus`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbostatus) | Show summary of uncommitted changes on the current branch |
| [`dumboDiff`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbodiff) | Document-level diff between two states |
| [`dumboReset`](https://github.com/dolthub/dumbodb/wiki/Commands#dumboreset) | Move branch HEAD to a target commit (soft or hard) |
| [`dumboRevert`](https://github.com/dolthub/dumbodb/wiki/Commands#dumborevert) | Revert a commit, creating a new inverse commit |
| [`dumboConflicts`](https://github.com/dolthub/dumbodb/wiki/Commands#dumboconflicts) | List or inspect conflicts from an in-progress merge/cherry-pick/rebase |
| [`dumboResolveConflict`](https://github.com/dolthub/dumbodb/wiki/Commands#dumboresolveconflict) | Resolve a single document conflict (ours / theirs / custom) |
| [`dumboTag`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbotag) | Create, list, or delete tags at specific commits |
| [`dumboGC`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbogc) | Run garbage collection on the database's chunk store |
| [`dumboUndrop`](https://github.com/dolthub/dumbodb/wiki/Commands#dumboundrop) | Restore a soft-deleted database, or list databases available to undrop |
| [`dumboRemote`](https://github.com/dolthub/dumbodb/wiki/Commands#dumboremote) | Add, list, or remove a named remote |
| [`dumboClone`](https://github.com/dolthub/dumbodb/wiki/Commands#dumboclone) | Create a new database by cloning a remote |
| [`dumboPush`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbopush) | Push a commit to a branch on a remote |
| [`dumboFetch`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbofetch) | Download every branch from a remote into tracking refs |
| [`dumboPull`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbopull) | Fetch from a remote and merge into the current branch |
| [`dumboBackup`](https://github.com/dolthub/dumbodb/wiki/Commands#dumbobackup) | Back up a database to a URL, or restore one from it |

All commands have a `dolt*` alias (e.g. `doltCommit`, `doltMerge`). Use whichever prefix you prefer!

Full command reference: [Command Reference](https://github.com/dolthub/dumbodb/wiki/Commands)

## Example Usage
All examples below are using the `mongosh` shell, which is effectively JavaScript. There are equivalent operations for any MongoDB driver in your favorite language.

### Specifying a Branch
By default, all connections target the `main` branch. This is currently hard coded. Using the `getSiblingDB()` method, you can connect to a different branch by encoding the branch name in the database name. `@` is the delimiter between the database name and the branch name. For example, to connect to a branch named `mybranch`, you would connect to the database `mydb@mybranch`:

```js
var db = db.getSiblingDB("mydb@mybranch")
```

If you specify a revision rather than a branch name, then the database returned will be read-only and reflect the state of the database at that revision. For example, if you'd like to perform reads against the parent commit of the `main` branch, you can connect to `mydb@main~1`:

```js
var db = db.getSiblingDB("mydb@main~1")
```

Alternatively you can use a commit hash to create a read-only connection to that commit:

```js
var db = db.getSiblingDB("mydb@v9ra3pmi0f6kotj5k3fganpmb3oi9t1k")
```

### Committing Changes
Say you want to stick two documents into the "items" collection, then commit them:

```js
var db = db.getSiblingDB("mydb@main")
db.items.insertOne({ _id: 1, label: "alpha", score: 10 })
db.items.insertOne({ _id: 2, label: "beta",  score: 20 })
db.runCommand({ dumboCommit: 1, message: "baseline", author: "alice <alice@acme.com>" })
```

The last command creates a new commit with the two inserted documents, and outputs the commit details:
```js
{
  commitId: 'egqis00l0vqg5kd7gbje8k1k6g7dl7ja',
  branch: 'main',
  message: 'baseline',
  author: 'alice <alice@acme.com>',
  timestamp: ISODate('2026-04-28T23:12:23.621Z'),
  committer: 'alice <alice@acme.com>',
  committerTimestamp: ISODate('2026-04-28T23:12:23.621Z'),
  ok: 1
}
```
_Note that there is no need to `add` items like you would with `git add`. DumboDB tracks all changes in the working set, and they will all be included in the next commit unless you explicitly discard them._

### Seeing Uncommitted Changes
Now let's modify those documents, and add a new one, but don't commit just yet:

```js
db.items.insertOne({ _id: 3, label: "gamma", score: 30 })
db.items.updateOne({ _id: 1 }, { $set: { score: 99 } })
db.items.deleteOne({ _id: 2 })
```

At this point, if we run `dumboStatus`, we can see a summary of the uncommitted changes:

```js
db.runCommand({dumboStatus: 1})
```
Will output the summary of your changes. Specifically, it shows that in the 'items' collection, you have 1 added document, 1 modified document, and 1 removed document:
```js
{
  branch: 'main',
  dirty: true,
  readonly: false,
  changes: [
    {
      type: 'collection',
      name: 'items',
      status: 'modified',
      documents: { added: 1, modified: 1, removed: 1 },
      indexes: { added: [], removed: [], modified: [] },
      metadata: {}
    }
  ],
  ok: 1
}
```
If you need more detail, you can run `dumboDiff`. When called with no additional arguments, it will print all of the changes in your session. Specifically everything that is not committed. These are the changes that will be committed when you run `dumboCommit`.

```js
db.runCommand({ dumboDiff: 1 })
```
Will produce:
```js
{
  collections: [
    {
      name: 'items',
      status: 'modified',
      added: [ { _id: 3, label: 'gamma', score: 30 } ],
      removed: [ { _id: 2, label: 'beta', score: 20 } ],
      modified: [
        {
          _id: 1,
          diff: [ { type: 'modified', path: '$.score', from: 10, to: 99 } ]
        }
      ]
    }
  ],
  ok: 1
}
```

### Seeing What Changed
You can specify the `from` and `to` arguments to `dumboDiff` to see the changes between any two commits. For example, if you want to see the changes between the current state of your session and the last commit, you can run:

```js
db.runCommand({ dumboDiff: 1, from: "HEAD~1", to: "HEAD" })
```

The `dumboLog` command will show you the commit history for the current branch, starting with the most recent commit.

```js
db.runCommand({ dumboLog: 1, limit: 2 })
{
  commits: [
    {
      commitId: 'v9ra3pmi0f6kotj5k3fganpmb3oi9t1k',
      parent1:  'tqq1tn5qs0pns2j2uk5k1b2ufhqt9q3b',
      refs:     [ 'HEAD', 'main' ],
      message:  'alice order updated',
      timestamp: ISODate('2026-04-14T17:22:31.000Z'),
      author:   'alice <alice@acme.com>'
    },
    {
      commitId: 'tqq1tn5qs0pns2j2uk5k1b2ufhqt9q3b',
      parent1:  '5vi6e5t3riqpgh6fq0j1pf0r0imuqhsn',
      message:  'initial data',
      timestamp: ISODate('2026-04-14T09:00:00.000Z'),
      author:   'bob <bob@acme.com>'
    },
  ],
  ok: 1
}
```

### Branching and Merging
You can create a new branch with `dumboBranch`. In this example, you can see that a new variable `feature` is created to represent the new branch, and you can run commands against it directly:

```js
// Create the branch
db.runCommand({ dumboBranch: 1, branch: "feature" })
// "checkout"
var feature = db.getSiblingDB("mydb@feature")

feature.items.insertOne({ _id: 4, label: "delta", score: 40 })
feature.runCommand({ dumboCommit: 1, message: "add delta on feature branch", author: "alice <alice@acme.com>" })
```

The `dumboMerge` command will merge the changes from the `feature` branch back into whatever branch you are on. `db` is still connected to `main`, so when we run the merge command, it will merge `feature` into `main`, which in this case is a fast-forward merge, since `main` has not diverged from `feature`. The output of the merge command will show you the new commit that was created on `main` as a result of the merge.

```js
db.runCommand({ dumboMerge: 1, mergeIn: "feature"})
{
  commitId: 'gr2iofosqge0se1dcu2b1a1u42l6udd3',
  message: 'fast-forward',
  ok: 1
}
```
There are also legitimate merges which join two commit histories, complete with conflict detection and resolution. Look at the [Command Reference](https://github.com/dolthub/dumbodb/wiki/Commands) for more details and examples.

## Anonymous Usage Metrics
By default, a running DumboDB server reports anonymous usage metrics to DoltHub when it starts and once a day while it runs. This is a heartbeat that lets us count how many servers are running; it contains only an anonymous per-machine id, the DumboDB version, the OS platform, and the event type. It never includes your data, database or collection names, queries, or any personally identifying information. The server logs whether metrics are enabled at startup.

To disable metrics, use either the `--no-metrics` flag or the `DUMBODB_NO_METRICS=1` environment variable (equivalent):

```bash
# binary
$ dumbodb --data-dir /tmp/dumbodb-data --no-metrics

# Docker (append the flag after the image name, or set the env var)
$ docker run -p 27017:27017 dolthub/dumbodb:latest --no-metrics
$ docker run -p 27017:27017 -e DUMBODB_NO_METRICS=1 dolthub/dumbodb:latest
```

## Acknowledgements

DumboDB is built on two open-source projects:

- **[FerretDB](https://github.com/FerretDB/FerretDB)**  -- The wire protocol, connection handling, type system, and handler packages were adapted from FerretDB v1.24.2 (Apache 2.0). See [ACKNOWLEDGEMENTS](https://github.com/dolthub/dumbodb/blob/main/ACKNOWLEDGEMENTS) for details.
- **[Dolt](https://github.com/dolthub/dolt)**  -- The version-controlled storage engine powering every commit, branch, and merge.

## Roadmap

Before calling DumboDB beta, we need:

- Mongo Query Parity
- Branch Permissions
- Signed Executables
- Auto-GC
- Commit Signing / Tag Signing

After beta, **v1.0** will be the general availability release, with a focus on stability, performance, and usability improvements.
