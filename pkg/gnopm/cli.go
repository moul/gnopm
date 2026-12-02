package gnopm

import (
	"flag"
	"fmt"
	"io"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"
)

// buildVersion reports the module version and VCS revision stamped into the
// binary by the Go toolchain.
func buildVersion() (version, revision string, dirty bool) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(unknown)", "", false
	}
	version = info.Main.Version
	if version == "" || version == "(devel)" {
		version = "devel"
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			if len(s.Value) > 12 {
				revision = s.Value[:12]
			} else {
				revision = s.Value
			}
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	return version, revision, dirty
}

// Env is what every command gets: where the workspace is, where to write data,
// and where to write everything that is not data.
//
// The split is the whole reason `gnopm ls -q | xargs ...` works. Data goes to
// stdout and nothing else ever does, so a pipe receives module paths and not
// progress lines. Diagnostics, progress and warnings go to stderr, where they
// stay visible to a human and invisible to the pipe.
type Env struct {
	// Root is the workspace root: the directory holding gnowork.toml.
	Root string
	// Out receives data and nothing else, so callers can pipe it.
	Out io.Writer
	// Errw receives progress, warnings and diagnostics.
	Errw io.Writer
	// JSON and Quiet select the output shape.
	JSON, Quiet bool
	// Format is the -f go-template, applied once per record. Same flag name
	// and same semantics as `gno list -f`: a second spelling of an idea the
	// toolchain already has is worse than not having it.
	Format string
	// Verbose says what is being checked, and where each answer came from.
	// Everything it writes goes to Errw, so -v never reaches the pipe.
	Verbose bool
	// RPC and ChainID are the -rpc and -chainid overrides, empty when the
	// command did not declare them or the user did not pass them.
	//
	// They live here rather than being threaded through each call because
	// materializing a { chain } entry can happen under any command that syncs,
	// and a `gnopm get -rpc http://localhost:26657` whose own sync step then
	// went and asked gno.land instead would be absurd. Found exactly that way.
	RPC, ChainID string
	// Color says whether Errw may carry SGR escapes. See color.go: it is the
	// terminal-or-not question answered once, so no report line has to.
	Color bool
	// CacheDir is where chain answers persist between runs. "" is a cache that
	// remembers nothing: -no-cache, GNOPM_CACHE=off, or a machine with no home
	// directory. Left empty by anything that builds an Env directly, so a
	// caller has to opt in rather than inherit a user's cache by accident.
	CacheDir string
}

// NewEnv locates the workspace containing dir and returns an Env for it.
func NewEnv(dir string, out, errw io.Writer) (*Env, error) {
	root, err := FindRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Env{Root: root, Out: out, Errw: errw}, nil
}

func (e *Env) logf(format string, a ...any)   { fmt.Fprintf(e.Errw, format, a...) }
func (e *Env) printf(format string, a ...any) { fmt.Fprintf(e.Out, format, a...) }

// tracef is what -v prints: the running commentary on what is being checked.
//
// Nil-safe on every field, because the things that trace are also the things a
// caller constructs an Env for by hand, and a verbose flag is never worth a
// panic.
func (e *Env) tracef(format string, a ...any) {
	if e == nil || !e.Verbose || e.Errw == nil {
		return
	}
	fmt.Fprintf(e.Errw, format, a...)
}

// cacheDir is where this run may persist chain answers, "" for none.
func (e *Env) cacheDir() string {
	if e == nil {
		return ""
	}
	return e.CacheDir
}

// command is one subcommand.
type command struct {
	name    string
	aliases []string
	args    string
	short   string
	long    string
	flags   func(*flag.FlagSet) // command-specific flags, may be nil
	// anywhere marks a command that does not need a workspace. `gnopm
	// version` failing with "gnowork.toml not found" is absurd, and it is the
	// first thing anyone runs after installing.
	anywhere bool
	// records marks a command whose output is a sequence of values, so -f can
	// be applied to it. A command without them says so rather than accepting
	// the flag and printing nothing.
	records bool
	// completesModules marks a command whose positional argument is a package,
	// so shell completion offers the workspace's module paths and directories.
	completesModules bool
	// group is which heading this command appears under in the usage text.
	group string
	run   func(*Env, *flag.FlagSet, []string) error
}

var commands []*command

func init() {
	commands = []*command{
		{
			name: "init", args: "[dir]",
			group:    "everyday",
			anywhere: true,
			short:    "make this directory a gno workspace",
			long: `Writes gnowork.toml, the lock, and the .gitignore rule, then says what
to type next.

Nothing else creates a workspace. ` + "`gno mod init`" + ` writes a package's
gnomod.toml; this writes the thing that holds packages. gno owns the
package manifest, gnopm owns the workspace around it, and init does not
duplicate the other half.

gnowork.toml is empty on purpose, and the file says so: gno resolves
every package underneath it by the module line in its gnomod.toml, not
by its directory name, which is the premise this whole tool is built on.

Running it twice is fine. Running it inside an existing workspace is
refused, because nested workspaces resolve ambiguously and the nesting
is invisible from the directory you are standing in.`,
			run: cmdInit,
		},
		{
			name: "status", aliases: []string{"st"},
			group:   "everyday",
			records: true,
			short:   "show what the workspace resolves, and whether anything is out of date",
			long: `Reports how many modules the workspace can resolve, where they come
from, and whether the lock and the assembly are current.

Cheap and read-only. When something is out of date it says so and names
the command that fixes it, rather than fixing it behind your back.`,
			run: func(e *Env, fs *flag.FlagSet, args []string) error { return Status(e) },
		},
		{
			name: "sync", aliases: []string{"up"},
			group: "everyday",
			short: "make the state good: lock the tree, pin what left it, materialize the rest",
			long: `The one maintenance command. After it returns, the workspace is
consistent: gnomod.lock describes the working tree, every version it
pins to history is materialized under the assembly directory, and
anything the lock no longer mentions is gone.

A version that has left the tree, because its directory was deleted or
its module line was edited by hand, is pinned to the commit that still
holds its source, the way bump would have pinned it. That commit is
chosen on the default branch where one exists, because a squash merge
discards a branch's commits and would strand the pin. sync says which
version it pinned and where, since rewriting a lock entry is a larger
thing than the word "sync" suggests.

It refuses in one case only: a version that exists on no commit at all,
added and taken away again without ever being committed. There is
nothing to pin, so it names the two recoveries instead of guessing.

Idempotent and silent when there is nothing to do, so it is safe on a
Makefile prerequisite, a git hook, or every save. The git walk above
happens only when something actually left the tree.

Run it after adding or removing a package. bump runs it for you.

  -rpc, -chainid  skip chain discovery, for a local gnodev. Only reached
                  when a { chain } dependency is not in the download
                  cache yet; a warm cache needs no network at all.`,
			flags: func(fs *flag.FlagSet) {
				fs.String("rpc", "", "chain rpc endpoint, skipping discovery")
				fs.String("chainid", "", "chain id, skipping discovery")
			},
			run: func(e *Env, fs *flag.FlagSet, args []string) error { return Sync(e) },
		},
		{
			name: "bump", args: "<package>",
			group:            "everyday",
			completesModules: true,
			short:            "promote a package to its next version, in place",
			long: `Pins the outgoing version to a commit that still holds it, rewrites
the module line in gnomod.toml, and leaves the directory exactly where
it is. Then you edit the files and git diffs them properly.

<package> is a directory, a module path, or any unambiguous part of one:
"p/alice/md", "gno.land/p/alice/md/v0" and "md" all work.

Syncs before and after, so whatever still imports the outgoing version
resolves again without a second command.

Offline and literal: it does what you asked. -if-published is the
opt-in that lets it decide for itself.

  -to <n>         bump to v<n> instead of the next one
  -force          allow uncommitted changes in the package
  -if-published   bump only if the outgoing version is live or parked on
                  the chain its path names. A version nobody could import
                  is not worth a number, so an absent one is left alone
                  for you to edit in place, and the command exits 0
                  having done nothing. Costs one chain read.
  -rpc, -chainid  skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.Int("to", 0, "bump to this major version instead of the next one")
				fs.Bool("force", false, "allow uncommitted changes in the package")
				fs.Bool("if-published", false, "bump only if the outgoing version is on the chain")
				fs.String("rpc", "", "RPC endpoint (default: discovered from the package path)")
				fs.String("chainid", "", "chain id (default: discovered from the package path)")
			},
			run: cmdBump,
		},
		{
			name: "unbump", args: "<package>",
			group:            "everyday",
			completesModules: true,
			short:            "fold an unpublished version back into the one before it",
			long: `The inverse of bump, for the bump that should not have happened.

Two unpublished versions in a row is a number spent on nothing. A stack
of pull requests produces it by default: the first bumps v0 to v1 and
lands, the second is written against it, sees v1 taken and bumps to v2,
and the package reaches a chain as v2 with v1 existing nowhere.

unbump moves the module line back down and leaves the files alone, so
the work lands inside the version that had not shipped yet.

It reads the chain first and refuses in both directions, because a chain
takes nothing back: a published version cannot be withdrawn, and a
published version cannot be redefined by folding into it either.

  -force          skip the chain check, for an unreachable chain
  -rpc, -chainid  skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("force", false, "skip the chain check")
				fs.String("rpc", "", "RPC endpoint (default: discovered from the package path)")
				fs.String("chainid", "", "chain id (default: discovered from the package path)")
			},
			run: cmdUnbump,
		},
		{
			name: "ls", aliases: []string{"list"}, args: "[pattern]",
			group:            "inspect",
			completesModules: true,
			records:          true,
			short:            "list resolvable modules and where their source is",
			long: `Lists every module in the lock. An optional pattern filters by
substring against the module path or its directory.

  -q       module paths only, one per line, for piping
  -json    full records as JSON
  -f       go-template over each record, as ` + "`gno list -f`" + ` does:
           {{.Module}} {{.Source}} {{.Dir}} {{.Commit}} {{.Hash}}
  -pinned  only versions materialized from history
  -tree    only versions in the working tree`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("pinned", false, "only versions pinned to history")
				fs.Bool("tree", false, "only versions in the working tree")
			},
			run: cmdLs,
		},
		{
			name: "doc", args: "[package] [symbol]",
			group:            "inspect",
			completesModules: true,
			records:          true,
			short:            "the documentation for a package, version included",
			long: `Documentation as a first-class command, the way ` + "`go doc`" + ` is.

  gnopm doc                       the package you are standing in
  gnopm doc p/alice/md/v1         one package
  gnopm doc p/alice/md/v1 Bold    one symbol
  gnopm doc p/alice/md/v1 Builder a type, and its methods

Two things make this more than ` + "`go doc`" + ` on a directory.

It documents a version that has NO directory. That is the whole point of
the lock: a superseded version is pinned to history and materialized on
demand, and it is exactly the version somebody is asking about when they
find an old import. ` + "`gnopm sync`" + ` has to have materialized it first.

And it needs no gno toolchain. gno source is Go syntax, so the standard
library parses it. Nothing here type-checks, and nothing needs to: a
signature and a doc comment are syntax.

The package is resolved against the lock, so it takes a module path, a
directory, or any unambiguous part of one. Test files are excluded, as
go doc excludes them.

  -u      include unexported declarations, as ` + "`go doc -u`" + ` does
  -json   every declaration as a record
  -f      go-template over each declaration`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("u", false, "include unexported declarations")
			},
			run: cmdDoc,
		},
		{
			name: "get", args: "<package-path>...",
			group: "everyday",
			short: "fetch a dependency that lives only on a chain",
			long: `Reads a package's source back off the chain its path names, records it
in gnomod.lock as { chain }, and materializes it so the import resolves.

<package-path> is the full path, because that is its address on a chain:
gno.land/p/alice/md/v1, not md. gnopm publish names the ones this
workspace imports and cannot resolve.

The files land in a download directory shared by every workspace on this
machine, so fetching a package once is enough. gnopm env says where.

get is the command that writes; sync only satisfies what get already
decided, the way go build never adds a dependency. A path already in this
workspace, or already pinned to this repository's history, is refused
rather than fetched: one module path resolves to one place.

A chain package is immutable by construction, since addpkg on an occupied
path fails, so the recorded hash pins something that cannot change and
verify proves a downloaded dependency exactly as it proves a pinned one.

  -rpc, -chainid  skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.String("rpc", "", "chain rpc endpoint, skipping discovery")
				fs.String("chainid", "", "chain id, skipping discovery")
			},
			run: cmdGet,
		},
		{
			name:  "vendor",
			group: "chain",
			short: "commit the source of every chain dependency into vendor/",
			long: `Copies each { chain } dependency into vendor/<package-path>/, so this
repository carries every byte its build uses and needs no chain, no
cache and no network to build.

It does not touch gnomod.lock. The entry stays { chain }, which keeps
the two things worth keeping: which chain the bytes came from, and the
hash that proves they are the right ones. So vendoring is not a
different kind of dependency, it is the same dependency with a local
copy, and verify proves it either way.

The fill order is vendor/, then the shared download cache, then the
chain. Unvendoring is deleting the directory: sync falls back.

Vendored packages are not yours to bump or publish, and gnopm treats
them that way: the workspace scan does not descend into vendor/, so
nothing there is ever mistaken for a package you own.

Takes no arguments. A tree that needs a chain for some of its
dependencies still needs a chain, so there is no partial vendoring.`,
			run: cmdVendor,
		},
		{
			name: "why", args: "<module>",
			group:            "inspect",
			completesModules: true,
			records:          true,
			short:            "who still imports this version",
			long: `Lists the modules that import <module>, one per line.

The question bump raises and the question tidy answers silently, so it is
worth being able to ask directly: before dropping a pinned version you
want to know what would stop resolving.

<module> is a module path, a directory, or any unambiguous part of one.
With no argument, the package the working directory is in. It is resolved
against the lock rather than against the tree, so a version that no longer
has a directory can still be asked about.

Both halves of the workspace are searched: the working tree and the
materialized assembly. A superseded version importing an older one is how
a chain of versions stays alive, and a graph built from the tree alone
would report that older version as unused.

Silent on stdout when nothing imports it, so an empty answer pipes as
empty.

  -q      importer paths only, one per line
  -json   the module and its importers
  -f      go-template over each importer: {{.Importer}} {{.Module}}`,
			run: cmdWhy,
		},
		{
			name: "search", args: "<term>",
			group:    "chain",
			anywhere: true,
			short:    "find a published package on the chain",
			long: `Lists live package paths matching a term. Three shapes:

  gnopm search gno.land/p/moul   a path prefix, asked of the chain directly
  gnopm search @moul             a namespace: both p/ and r/, resolved chain-side
  gnopm search avl               a word, scanned over one page of paths

npm and cargo query a service somebody operates, which can rank,
spam-filter, go down, and disagree with what you end up installing.
gno's registry is the chain, so this is a state query over the live key
space: exact, unranked, and identical to what importing that path would
resolve to.

Works outside a workspace, because finding a package is what you do
before you have one.

  -limit    how many paths to ask for. The chain defaults to 1000 and
            caps at 10000
  -rpc, -chainid  skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.Int("limit", 0, "how many paths to ask the chain for")
				fs.String("rpc", "", "chain rpc endpoint, skipping discovery")
				fs.String("chainid", "", "chain id, skipping discovery")
			},
			run: cmdSearch,
		},
		{
			name:    "outdated",
			group:   "chain",
			records: true,
			short:   "which imported versions have a newer one on the chain",
			long: `Reports, for every versioned module in gnomod.lock, whether the chain
its path names has published a higher version.

npm and cargo need a registry API, a semver parser and a policy about
what "newer" means under a range. Here a version is the last element of
the import path and the numbers are consecutive, so the question is
whether .../v(n+1) exists, which is one query against a chain that can
never redefine or withdraw what it published. The answer is exact
rather than a best guess.

It changes nothing, and there is no gnopm update. A newer version is a
different import path, so moving to it is editing the import: there is
no range to re-solve and nothing moves under you.

It looks a few numbers past yours rather than only the next one,
because a version skipped by a stack of pull requests leaves a real
hole and stopping at it would report nothing.

  -rpc, -chainid  skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.String("rpc", "", "chain rpc endpoint, skipping discovery")
				fs.String("chainid", "", "chain id, skipping discovery")
			},
			run: cmdOutdated,
		},
		{
			name: "tree", args: "[package]...",
			group:            "inspect",
			completesModules: true,
			short:            "the dependency tree, in the terminal",
			long: `Prints the import graph as an indented tree, rooted at every package
nothing else imports, or at the packages you name.

The same graph gnopm graph draws. graph emits DOT, which is right for a
file you pipe into graphviz or keep in CI; this is right for the
question people actually ask, typed once and read once, on a machine
with no graphviz.

A dependency outside gnomod.lock is marked "(not in this workspace)".
It is not hidden on purpose: that is exactly what gnopm publish calls a
blocker, and a tree that disagreed with publish would be worse than no
tree.

  -ascii  box-drawing characters replaced by ASCII, for a terminal that
          lies about its encoding
  -all    expand a subtree every time it appears instead of marking the
          repeat with (*)`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("ascii", false, "draw with ASCII instead of box-drawing characters")
				fs.Bool("all", false, "expand repeated subtrees instead of marking them")
			},
			run: cmdTree,
		},
		{
			name: "graph", args: "[package]",
			group:            "inspect",
			completesModules: true,
			short:            "the dependency graph, as graphviz DOT",
			long: `Writes the import graph on stdout as graphviz DOT, so

  gnopm graph | dot -Tsvg > graph.svg

works and anyone can restyle it. -svg renders it here instead, when graphviz
is on PATH, and falls back to DOT with one line on stderr when it is not.
DOT is the default rather than a picture because a default that changes
shape depending on what happens to be installed makes the same command
write two different files on two machines.

With no argument, the whole workspace. With a package, its neighbourhood:
everything it imports and everything that imports it, transitively, which
is what somebody standing in a package wants to know.

Nodes say what they are. A realm and a package are coloured differently, a
version pinned to history is dashed because it has no directory left, and a
module this workspace only imports is greyed because nothing here can bump
or publish it.

  -deps         only what it imports
  -dependents   only what imports it, which is ` + "`gnopm why`" + ` drawn
  -latest       one node per package, its highest version only: the graph
                for a README. An approximation on purpose: an edge onto an
                older version is redrawn onto the latest, and a version
                importing its own predecessor disappears
  -changed <ref>  only what changed since <ref>, plus one hop of context.
                  ` + "`auto`" + ` uses the ref verify detects.
  -internal     drop modules this workspace does not contain
  -svg          render with graphviz
  -json         nodes and edges`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("deps", false, "only what it imports")
				fs.Bool("dependents", false, "only what imports it")
				fs.Bool("latest", false, "one node per package, its highest version only")
				fs.String("changed", "", "only what changed since this ref, plus one hop")
				fs.Bool("internal", false, "drop modules this workspace does not contain")
				fs.Bool("svg", false, "render with graphviz when it is on PATH")
			},
			run: cmdGraph,
		},
		{
			name: "publish", aliases: []string{"deploy"}, args: "[pattern]",
			group:            "chain",
			completesModules: true,
			short:            "publish what is missing on the chain, in dependency order",
			long: `Reads the chain the package paths point at, reports what is live,
parked or absent there, and publishes the rest, ordered so a dependency goes
up before its dependents.

Packages are grouped into dependency LAYERS, and each layer goes up as one
transaction: one passphrase prompt for the whole layer instead of one per
package. A layer is packages that do not import each other, so the order they
execute in cannot matter. A dependent waits for the layer after its dependency,
which is the only ordering the chain cares about. 80 packages five layers deep
is 6 prompts, not 80.

Batching needs to know which address will sign, because every message carries
it as a field. gnopm asks gnokey to list its keys; -addr names it outright.
If neither answers, publish falls back to a transaction per package and says
so, because more prompts beats refusing to publish.

gnopm holds no key and signs nothing: gnokey does, and it asks for the
passphrase exactly as it would if you had typed the command yourself. It stops
at the first failure.

  gnopm publish                       # read the report, then publish
  gnopm publish -print                # write the commands out, run nothing
  gnopm publish -one-tx-per-package   # a transaction each, the unbatched shape
  gnopm publish -skip-blocked         # publish what can go up, exit 3, name the rest
  gnopm publish -o tx.json            # write the documents somewhere of your own
  gnopm publish -republish moul/home  # replace a live private realm with the tree's copy
  gnopm publish -republish-docs …     # ... even when only the README moved

Layers are what is batched, not the whole graph. Messages in one transaction do
share a store and run in order, so in principle a dependent could follow its
dependency inside a single transaction; a chain running an inert submission
policy PARKS a submission instead of making it live, so the dependency the next
message needs would not be there to import. Layering is correct under both.

A transaction is also capped at 70% of a block's gas, which is the ratio above
which the chain's dynamic gas price rises, so a batch never becomes the block
that raises the price the rest of the same publish pays.

By default the report names only what the run will act on or what blocks it;
packages already on chain are one summary line. -v lists every package.

-print is the way to see a plan without acting on it. Save what it writes to a
file and run that; do NOT pipe it into sh, because a pipe takes stdin away and
gnokey cannot prompt for the passphrase.

An optional pattern filters by substring against the module path or its
directory, and what it names brings its dependencies with it: a package
cannot go up before what it imports, so naming one realm plans whatever it
imports from this workspace too, ahead of it. Only an import that is in
neither this workspace nor the chain stops the plan.

A version pinned to this repository's own history publishes exactly like one
in the working tree: same ordering, same layering, same hash discipline. Its
bytes come from the assembly gnopm sync materializes, proved against the hash
in gnomod.lock before anything is sized or signed, and its [source] section
names the pinned commit rather than HEAD. No pattern selects one on its own,
because publishing every version this repo ever cut is not what a bare
"gnopm publish" means; it enters the plan when something being published
imports it, or when you name it: gnopm publish p/moul/ulist/v0.

A dependency whose source is { chain } is NOT publishable, and that is a
decision. Its bytes were read back off a chain rather than written here, and
its path sits in a namespace bound to whoever claimed it first, so the
add_package would be refused. Vendor it or ask its author to deploy it.

The chain is read in one concurrent batch behind a progress bar on stderr,
not one blocking query per package.

The chain is discovered from the package path, so gno.land/... resolves to
https://gno.land and the rpc and chain id it advertises. Override with -rpc
and -chainid for a local gnodev.

Asking a chain about two hundred packages is two hundred round trips, so the
one answer that cannot change is kept between runs. A path live on a chain
stays live, so ~/.gnopm/live/<chain-id> remembers it and later runs only ask
about what is missing. Parked and absent are never remembered: a parked
submission can still be enabled or rejected, and absent is the state of the
version you are about to publish.

  -key      gnokey key name for the emitted commands (default: the namespace
            in the package path, since a namespace is its owner)
  -rpc         RPC endpoint, skipping discovery
  -chainid     chain id, skipping discovery
  -gnokey-cmd  the client to emit, if not "gnokey": a wrapper, a path, or
               anything taking the same arguments
  -print       write the commands out and run nothing. The old default, and
               what a review, an audit trail or a ceremony wants.
  -o <file>    write the transaction documents here instead of under ~/.gnopm.
               A tm2 transaction carries a list of messages, so one signature
               and one broadcast covers a whole layer: it lands or it does not,
               which removes the half-deployed state a script can leave behind.
               It is also the shape a multisig ceremony needs, with -print.
               Named <file>.1, <file>.2 and so on, one per transaction.
  -min-gas N   each package's gas_wanted is at least N. The estimate is
               size-based and cannot see what init() does, so a package that
               builds state at deploy time can outgrow it and fail after the fee
               is paid. Measure it where it is already deployed (a testnet) and
               pass that, with margin; the fee scales with it.
  -one-tx-per-package
               a transaction each, the unbatched shape. What to reach for when
               a layer is too big to review in one document, or when you want a
               failure to stop at exactly one package.
  -skip-blocked
               leave the blocked packages out and publish the rest.

               By default one blocked package refuses the whole run, and that
               is still the default: a plan that quietly omits something is
               how a half-deployed workspace happens. But the refusal has a
               blast radius out of proportion to the diagnosis. Five packages
               importing a version no chain can supply stopped the other 306
               from being PLANNED, and a plan costs nothing and signs nothing.

               The diagnosis does not get quieter. Every skipped package is
               printed twice, once on its own row and once in a block of its
               own before the plan, each naming the dependency that stops it.

               Anything importing a skipped package is skipped too, worked
               out from the graph rather than from a list, so the transitive
               case is the same case.

               EXIT CODE 3, not 0 and not 1: the run published what it could
               and left the rest, which is neither "did everything asked" (0)
               nor "did nothing" (1). 3 rather than 2 because 2 is
               conventionally a usage error.
  -addr        the creator address: it is a field of every message, so batching
               cannot start without it. Default: asked of the key list. Without
               it publish still works, one transaction per package.
  -republish   also send a package that is ALREADY LIVE, to replace it.

               publish normally answers "what is absent", which is the right
               question exactly once per package. A realm at a path something
               external hard-codes never gets a second version, so the only way
               to ship a code change is to send MsgAddPackage at the same path
               again. gno.land allows that for a package whose mempackage
               declared private = true, bound to the address in [addpkg].creator.

               Opt-in, and checked rather than forced. A package is republished
               only when BOTH hold, and the report says which one failed:

                 - the chain's copy declares private = true. A public package
                   refuses a second one at the same path, and the flag binds at
                   the first publish and can never be changed.
                 - its source differs from the chain's copy. Re-sending
                   identical bytes spends gas and resets state to arrive where
                   it already was.

               A difference that is ONLY documentation is reported, with the
               files named, and not proposed. addpkg uploads every .md in the
               package directory, so a README travels on chain and is edited far
               more often than the code beside it: without this, correcting a
               sentence of prose leaves the realm reading as out of date until
               somebody wipes its state, and a typo fix looks exactly like a code
               change in the report.

               The rule is the narrowest one that fixes that: documentation
               means a name ending in .md, and nothing else. Notably NOT "files
               that cannot change behaviour", which would also cover test files:
               that is an argument about the VM, and being wrong about it costs
               refusing to publish something the author wanted.

  -republish-docs
               include it anyway. Implies -republish.

               ⚠️ A redeploy re-runs init() and RESETS realm state. Everything
               the realm accumulated since it went up is gone. Nothing gnopm can
               read says whether that mattered, which is why this is a flag and
               not a default.

               Only packages the pattern named are considered. A dependency
               pulled in to satisfy an import is never republished: replacing it
               because something else mentions it is not what was asked.

  -max-deposit AMOUNT, or PATH=AMOUNT
               the storage-deposit ceiling, overriding the size rule. Amounts
               read as ugnot, or 15gnot. Repeatable; PATH may be the canonical
               path or the upload path, and wins over a bare AMOUNT.

               The default is 4x the source lock for a pure package, floor
               5 GNOT, and 20x for a realm, floor 50 GNOT: a realm's init()
               writes state its source size cannot predict. Only what is
               actually stored is locked, so headroom costs nothing. On a chain
               that parks submissions the ceiling is fixed at submit, and an
               enable whose init() needs more is refused every time.

  -repark      submit again a package this key PARKED with a ceiling below the
               one this run offers. The chain replaces a parked submission from
               the same creator in place, no withdraw needed; another creator's
               is refused, and anything live is never touched. Read from
               vm/qpkgmeta_json, which is what reports the parked ceiling.

  -source     write [source] (repository, path, commit) into the uploaded
               gnomod.toml, never into the working tree. On by default; only a
               repository GitHub says is public is named, unless the file
               declares [source] itself. -source=false to send the file as is.

  -path        where packages go on THIS chain. Default auto.

               A gno package path is its authorization: r/sys/names grants
               add_package only where the namespace IS the signer's address, or
               where r/sys/users resolves it to the signer. So
               gno.land/r/moul/zones/v0 can only be sent by the key that owns
               the name "moul" on that chain, and no other key can rehearse this
               workspace on a testnet under the paths it will carry on mainnet.

               The canonical path stays in the tree. Where the signer may not
               use that namespace, the UPLOAD goes under the signer's own
               address path, which needs no registration anywhere, and the
               intra-workspace imports move with it: an import names a package
               by path, so a package that moved while its imports did not is a
               package whose dependencies do not exist on the target chain.
               Imports of anything outside this workspace are left alone.

                 auto       ask the chain's own verifier, once per namespace,
                            and move only what it says this signer may not use.
                            On mainnet with the owner's key nothing moves.
                            Anything the chain will not answer is left alone.
                 canonical  never move. The old behaviour.
                 address    move everything not already under the signer's
                            address, without asking.

               A path that moves also gets a [[deployment]] row in the tree's
               gnomod.toml, recording the chain, the path, the URL, the revision
               and the time. That table is the mirror of [source]: it goes in
               the tree and is stripped from every upload, on every chain.

               gnomod.toml has a replace directive and it is NOT the answer:
               the chain refuses a package that carries one outright
               ("development packages are not allowed"). There is no path
               aliasing on chain either. Rewriting the uploaded copy is the only
               mechanism that exists.

  -web         the gnoweb origin to build a recorded URL from. Default: the
               origin the chain was discovered from, or the RPC host with a
               leading "rpc." removed.

  -wait        after broadcasting, poll until the uploaded paths are live, and
               report what actually went live rather than what was accepted. A
               chain with the inert policy PARKS a submission, so a green
               broadcast is not a deploy. Default 90s; 0 skips the poll, and
               then nothing is recorded because nothing is known.

  -record      write the [[deployment]] rows for what went live under a moved
               path, and drop a chain's rows once the CANONICAL path goes live
               there: the rehearsal is over and a stale testnet URL is worse
               than none. On by default. -keep-deployments keeps them.

  -v           say what is checked and whether the chain or the cache answered
  -no-cache    ask the chain everything, ignoring ~/.gnopm`,
			flags: func(fs *flag.FlagSet) {
				fs.String("key", "", "gnokey key name (default: the namespace in the package path)")
				fs.String("rpc", "", "RPC endpoint (default: discovered from the package path)")
				fs.String("chainid", "", "chain id (default: discovered from the package path)")
				fs.String("gnokey-cmd", "", `the client command to run (default "gnokey")`)
				fs.Bool("print", false, "write the commands out instead of running them")
				fs.String("o", "", "write the unsigned transaction documents here instead of the cache")
				fs.String("addr", "", "the creator address (default: asked of `gnokey list`)")
				fs.Bool("one-tx-per-package", false, "a transaction each, instead of one per dependency layer")
				fs.Bool("skip-blocked", false, "publish what can go up, leaving out blocked packages and everything importing them; exits 3")
				fs.Int("min-gas", 0, "gas_wanted at least this per package: a figure measured on a testnet, for an init() the size estimate cannot see")
				fs.Bool("republish", false, "also replace a live package whose source has changed, when the chain's copy is private")
				fs.Var(&depositFlag{}, "max-deposit", "storage-deposit ceiling: 15gnot for every package, or path=15gnot for one; repeatable")
				fs.Bool("repark", false, "submit again a package this key parked with a deposit ceiling below what this run offers")
				fs.Bool("republish-docs", false, "with -republish, include a package whose only changes are .md files")
				fs.Bool("source", true, "write [source] (repository, path, commit) into the uploaded gnomod.toml; never into the working tree")
				fs.String("path", "auto", "where packages go on this chain: auto, canonical or address")
				fs.String("web", "", "gnoweb origin for the recorded URL (default: derived from the RPC host)")
				fs.Duration("wait", 90*time.Second, "after broadcasting, poll until the uploaded paths are live; 0 to skip")
				fs.Bool("record", true, "write [[deployment]] rows into the tree for what went live under a moved path")
				fs.Bool("keep-deployments", false, "with -record, keep the rows for a chain even after the canonical path goes live")
			},
			run: cmdPublish,
		},
		{
			name:  "merge-lock",
			group: "prove and repair",
			short: "resolve a conflicted gnomod.lock, then sync",
			long: `Squash-merging a base branch makes every stacked branch conflict on
gnomod.lock, and taking a side loses pins silently. --ours drops whatever
the base added that this branch never had an entry for; sync does not
restore it, because it carries over entries the old lock already had and
these were never in it; and verify then passes, because a lock that never
mentions a version is consistent, just poorer. Whatever imported those
versions stops resolving later, somewhere else.

The rule needs no judgement, which is why it belongs in the tool:

  both sides identical               either
  only one side has the module       that side
  { dir } against { commit, hash }   the pinned one

The third row follows from what a pin means: the side that pinned a
version is the side that bumped past it, so that version has to stay
resolvable from history.

It reads the merge stages out of the index rather than parsing conflict
markers, writes the union, ` + "`git add`" + `s it, and syncs. It refuses, naming
both commits, when one module is pinned to two different commits, which
is the one genuinely ambiguous case and is not what a squash merge
produces.

It says what it took from each side. The failure mode here is a pin
disappearing without anyone noticing, so silence is the wrong default.

  -n   print the resolution and change nothing`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("n", false, "print the resolution and change nothing")
			},
			run: cmdMergeLock,
		},
		{
			name: "verify", aliases: []string{"check"},
			group: "prove and repair",
			short: "prove every pinned version still reproduces (the CI guard)",
			long: `Writes nothing, exits non-zero with what to run.

Where status takes a cheap glance, verify does the expensive proof: it
re-reads every pinned version out of git history and re-hashes it, so a
rewritten or garbage-collected commit is caught rather than discovered
much later by somebody whose build stopped working.

-deployed asks a different question, and the one no local check can
answer: are the bytes running on the chain the bytes in this tree. It
reads every live package back with vm/qfile and compares it against
exactly what addpkg would upload. A build can be reproducible and still
be deploying something nobody reviewed.

It runs instead of the local proof rather than in addition, so the
cheap check never becomes hostage to a chain being reachable. A
published path cannot be redefined, so a mismatch is real rather than a
race, and the fix is always a new version.

Needs full git history. A shallow clone has none of the pinned commits.

  -upstream <ref>  additionally require every pinned commit to be reachable
                   from <ref>. A pin to a commit that exists only on this
                   branch dies when the branch is squash-merged, so CI runs
                   this with -upstream origin/main.
  -deployed        compare every live package with the chain instead
  -rpc, -chainid   skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.String("upstream", "", "also require every pin to be reachable from this ref (for CI on a pull request)")
				fs.Bool("deployed", false, "read every live package back off the chain and compare it with the tree")
				fs.String("rpc", "", "chain rpc endpoint, skipping discovery")
				fs.String("chainid", "", "chain id, skipping discovery")
			},
			run: func(e *Env, fs *flag.FlagSet, args []string) error {
				if flagBool(fs, "deployed") {
					// On its own, not in addition. The local proof is about
					// this repository being internally consistent and needs no
					// network at all; this is a different question with a
					// different cost, and folding them together would make the
					// cheap check hostage to a chain being reachable.
					return VerifyDeployed(e, flagString(fs, "rpc"), flagString(fs, "chainid"))
				}
				return VerifyWith(e, flagString(fs, "upstream"))
			},
		},
		{
			name:  "tidy",
			group: "prove and repair",
			short: "make the whole workspace right, however long it takes",
			long: `The heavy one. sync is the cheap, silent, idempotent command a
Makefile prerequisite calls; tidy is the one you run when you want it
right, and it is allowed to cost git walks and chain reads.

Five passes:

  1. sync, so the lock describes the working tree and everything it
     pins is materialized.
  2. drop a version nothing imports. For one pinned to git history that
     needs a second condition, that its commit never reached the default
     branch, because a branch commit can disappear and a version others
     may depend on must not. A { chain } dependency needs no second
     condition: the bytes are on a chain that cannot delete or redefine
     them, so gnopm get brings the identical package back.
  3. verify, the expensive proof: every pinned version is re-read out of
     git history and re-hashed, so a rewritten or garbage-collected
     commit is caught here rather than by whoever's build breaks next.
     It runs after the drop, so it proves the tidied lock.
  4. fetch an import that resolves nowhere and is live on the chain its
     path names. Only live: a parked path is a submission an approver
     can still reject, and an absent one is a typo, so both are reported
     rather than recorded.
  5. ask the chain which of these version numbers ever meant anything.
     A version can sit on the default branch for months having been
     published to nobody, and no local check can see that. Where a
     version is absent and so is the one below it, the bump between them
     was spent on nothing, and tidy names the unbump that folds it back.

It writes only what is safe to write unasked. Pass 5 reports: folding a
version away changes a package's identity, so that stays a deliberate
gnopm unbump, one package at a time.

  -n              print what would change and change nothing
  -offline        skip the chain pass
  -rpc, -chainid  skip chain discovery, for a local gnodev`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("n", false, "print what would change and change nothing")
				fs.Bool("offline", false, "skip the chain pass")
				fs.String("rpc", "", "RPC endpoint (default: discovered from the package path)")
				fs.String("chainid", "", "chain id (default: discovered from the package path)")
			},
			run: func(e *Env, fs *flag.FlagSet, args []string) error {
				return Tidy(e, TidyOptions{
					DryRun:  flagBool(fs, "n"),
					Offline: flagBool(fs, "offline"),
					RPC:     flagString(fs, "rpc"),
					ChainID: flagString(fs, "chainid"),
				})
			},
		},
		{
			name:     "clean",
			group:    "prove and repair",
			anywhere: true,
			short:    "remove what gnopm generated and can rebuild",
			long: `Removes the assembly directory, which holds the versions rebuilt from
git history. Nothing there is source: ` + "`gnopm sync`" + ` rebuilds it byte for
byte from gnomod.lock.

The alternative is a line of rm -rf in every adopting repository's
Makefile, which is the wrong owner: gnopm created the directory and gnopm
knows its name.

  -n       print what would go and remove nothing
  -cache   also remove the shared chain cache (~/.gnopm), the way
           go clean -cache does. Off by default: the assembly belongs to
           this workspace, the cache is shared with every other one on the
           machine. On its own it needs no workspace.`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("n", false, "print what would go and remove nothing")
				fs.Bool("cache", false, "also remove the shared chain cache")
			},
			run: cmdClean,
		},
		{
			name: "completion", args: "[bash|zsh|fish]",
			group:    "automation",
			anywhere: true,
			short:    "print the shell completion script",
			long: `Prints a completion script on stdout. With no argument, the shell is
detected from $SHELL.

  bash   gnopm completion bash > /etc/bash_completion.d/gnopm
  zsh    gnopm completion zsh > "${fpath[1]}/_gnopm"
  fish   gnopm completion fish > ~/.config/fish/completions/gnopm.fish

Or, for the current shell only:

  eval "$(gnopm completion bash)"
  eval "$(gnopm completion zsh)"
  gnopm completion fish | source

All three scripts are thin: they ask the binary for candidates rather than
carrying their own list, so a flag added today completes today. What earns
the feature is package names, which gnopm already resolves fuzzily and a
static script could not offer at all.`,
			run: func(e *Env, fs *flag.FlagSet, args []string) error {
				shell := ""
				if len(args) > 0 {
					shell = args[0]
				}
				if len(args) > 1 {
					return fmt.Errorf("completion takes one shell, got %d", len(args))
				}
				return Completion(e, shell)
			},
		},
		{
			name:    "env",
			group:   "inspect",
			records: true,
			short:   "show what gnopm worked out about this workspace",
			long: `Everything gnopm detected rather than was told: the workspace root,
the lock, the assembly, the upstream ref verify checks against, and the
gno home it caches beside.

If a command surprises you, this shows the inputs it surprised you
with.`,
			run: func(e *Env, fs *flag.FlagSet, args []string) error { return cmdEnv(e) },
		},
		{
			name:     "version",
			group:    "inspect",
			anywhere: true,
			records:  true,
			short:    "print the gnopm version",
			run:      func(e *Env, fs *flag.FlagSet, args []string) error { return cmdVersion(e) },
		},
		{
			name: "tool", args: "ci [github]",
			group: "automation",
			short: "run a gnopm tool: `ci` checks a repository and reports",
			long: `gnopm tool ci

Runs the checks a repository actually wants in CI and writes a Markdown
report: that the lock describes the working tree, that every pinned
version reproduces from history, that no pin would be discarded by a
squash merge, and that the branch did not edit a version the chain has
already published.

The published-edit check asks the chain what it would actually accept,
and that decides the verdict:

  absent              v0 was published to nobody, so it is still the
                      version to edit. Green, and the common case.
  live and private    a second addpkg at the same path is allowed, so
                      the edit can reach the chain. Reported, never
                      fatal, because the redeploy wipes realm state.
  anything else       no transaction will ever carry this edit. FAILS.

It costs one chain read, cached forever because the private flag
binds at the first publish, and skips itself when there is no chain to
reach.

The report goes to stdout and, in GitHub Actions, to the job summary.

  --comment       post it as one sticky pull request comment, updated in
                  place on later runs. Needs GITHUB_TOKEN.
  -rpc, -chainid  skip chain discovery, for a local gnodev.

The provider argument is optional; GitHub is detected from the
environment.`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("comment", false, "post the report as a sticky pull request comment")
				fs.String("base", "", "ref to compare against (detected by default)")
				fs.String("rpc", "", "chain RPC endpoint, skipping discovery")
				fs.String("chainid", "", "chain id, skipping discovery")
			},
			run: func(e *Env, fs *flag.FlagSet, args []string) error {
				if len(args) > 0 && args[0] != "ci" && args[0] != "github" {
					return fmt.Errorf("unknown tool %q. The only tool today is `ci`", args[0])
				}
				return CI(e, CIOptions{
					Comment: flagBool(fs, "comment"),
					Base:    fs.Lookup("base").Value.String(),
					RPC:     fs.Lookup("rpc").Value.String(),
					ChainID: fs.Lookup("chainid").Value.String(),
				})
			},
		},
		{
			name:  "badges",
			group: "inspect",
			short: "shields.io badges describing this workspace",
			long: `Markdown by default, the shields endpoint shape with -json.

Generated rather than hand-written, because a hand-written badge is a
claim nobody re-checks.`,
			run: func(e *Env, fs *flag.FlagSet, args []string) error { return Badges(e, e.JSON) },
		},
		{
			name:  "deversion",
			group: "prove and repair",
			short: "one-time migration: lift every pkg/vN directory up to pkg",
			long: `For a repository that still keeps each version in its own directory.

Pins every version to a commit first, so nothing can be lost, then lifts
the highest version of each package up a level with git mv so the change
reviews as renames, then re-locks and materializes.

Module lines are never touched, so no package path and no realm address
changes. Idempotent, and only touches directories that still carry a
version, so a branch opened before the migration can rebase and re-run
it to fix up just its own packages.

A package it cannot lift is reported and left where it is, and the rest
of the tree still migrates. It also reports what, outside the workspace,
named a directory that moved: the migration cannot fix a script or a
test that spells out a path, and the one thing worse than that list is
not having it.

  -n                print the plan and change nothing
  -skip <globs>     comma-separated, matched against the package
                    directory and every parent of it, for a subtree the
                    repository keeps out of the migration
  -keep-superseded  leave an older version in the directory it already
                    occupies, for a tree that is itself what consumers
                    read, instead of taking it out and leaving it to the
                    lock`,
			flags: func(fs *flag.FlagSet) {
				fs.Bool("n", false, "print the plan and change nothing")
				fs.String("skip", "", "comma-separated globs of package directories to leave alone")
				fs.Bool("keep-superseded", false, "keep superseded versions in the tree")
			},
			run: cmdDeversion,
		},
	}
}

func lookup(name string) *command {
	for _, c := range commands {
		if c.name == name {
			return c
		}
		for _, a := range c.aliases {
			if a == name {
				return c
			}
		}
	}
	return nil
}

// globalOption is one option that goes anywhere on the line, before or after
// the command name.
//
// One list, read by four things: the usage text, the parser that hoists them
// past the command name, the error when somebody invents one, and shell
// completion. They used to be three separate hard-coded lists, which is how
// `-v` and `-no-cache` ended up missing from the error that tells you which
// options are global.
type globalOption struct {
	name string
	// arg names the value it takes, "" for a boolean.
	arg  string
	help string
}

var globalOptions = []globalOption{
	{"C", "<dir>", "run as if started in <dir>"},
	{"q", "", "terse output, module paths only where that makes sense"},
	{"json", "", "machine-readable output"},
	{"f", "<tmpl>", "go-template over each record, as `gno list -f` does"},
	{"v", "", "say what is being checked, and where each answer came from"},
	{"no-cache", "", "ask the chain everything, ignoring ~/.gnopm"},
}

// recordCommands lists the commands -f applies to, read off the table rather
// than written out, because a hand-written list is a list that goes stale the
// next time a command gains records. This one already had: it named five while
// six were true.
func recordCommands() string {
	var out []string
	for _, c := range commands {
		if c.records {
			out = append(out, c.name)
		}
	}
	return strings.Join(out, ", ")
}

func lookupGlobal(name string) (globalOption, bool) {
	for _, g := range globalOptions {
		if g.name == name {
			return g, true
		}
	}
	return globalOption{}, false
}

// globalNames renders the list for an error message: "-C, -q, -json, ...".
func globalNames() string {
	out := make([]string, 0, len(globalOptions))
	for _, g := range globalOptions {
		out = append(out, "-"+g.name)
	}
	return strings.Join(out, ", ")
}

// groups order the command list in the usage text.
//
// Eighteen commands in one flat column is a wall, and the first thing anybody
// needs to know is which four they will type every day. The order is the order
// you meet them in.
var groups = []struct{ title, blurb string }{
	{"everyday", "the ones you type"},
	{"inspect", "read-only questions about this workspace"},
	{"chain", "what is deployed, and what it would take to deploy the rest"},
	{"prove and repair", "the guards, and the commands that fix what they find"},
	{"automation", "for CI, editors and shells"},
}

func usage(w io.Writer) {
	fmt.Fprint(w, "gnopm keeps a package's version in gnomod.toml instead of in its directory name.\n\n")
	fmt.Fprint(w, "usage: gnopm <command> [options]\n")
	width := 0
	for _, c := range commands {
		if len(c.name) > width {
			width = len(c.name)
		}
	}
	for _, g := range groups {
		var in []*command
		for _, c := range commands {
			if c.group == g.title {
				in = append(in, c)
			}
		}
		if len(in) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s: %s\n", g.title, g.blurb)
		for _, c := range in {
			fmt.Fprintf(w, "  %-*s  %s\n", width, c.name, c.short)
		}
	}
	fmt.Fprint(w, "\nglobal options, before or after the command name:\n")
	gw := 0
	for _, g := range globalOptions {
		if n := len(g.name) + len(g.arg) + 1; n > gw {
			gw = n
		}
	}
	for _, g := range globalOptions {
		name := "-" + g.name
		if g.arg != "" {
			name += " " + g.arg
		}
		fmt.Fprintf(w, "  %-*s  %s\n", gw+1, name, g.help)
	}
	fmt.Fprint(w, "\n`gnopm help <command>` for detail. Start with `gnopm status`.\n")
}

func helpFor(w io.Writer, c *command) {
	// c.args is empty for every command that takes no positional argument, and
	// interpolating it unconditionally put a trailing space on eight usage
	// lines. Invisible, and exactly the kind of thing that stops a help text
	// from being comparable against a golden file byte for byte.
	usageLine := "gnopm " + c.name
	if c.args != "" {
		usageLine += " " + c.args
	}
	fmt.Fprintf(w, "%s\n\n%s\n", usageLine, c.short)
	if c.long != "" {
		fmt.Fprintf(w, "\n%s\n", c.long)
	}
	if len(c.aliases) > 0 {
		fmt.Fprintf(w, "\naliases: %s\n", strings.Join(c.aliases, ", "))
	}
}

// suggest finds the closest command name, so a typo is one line of help and
// not a wall of usage.
// suggest names the command somebody probably meant, or "".
//
// Two rules, tried in order.
//
// A prefix wins outright, because an abbreviation is the commonest way to get
// a command name wrong and it is not a typo at all: `gnopm ver` means one of
// two things and saying both is more use than picking one.
//
// Otherwise edit distance, which is what the previous common-prefix version
// could not do: `gnopm grpah` shares one letter with `graph`, scored below the
// threshold, and answered "Run `gnopm help`". A transposition is the second
// commonest way to mistype a word and it is exactly the case a prefix score is
// blind to.
func suggest(name string) []string {
	if name == "" {
		return nil
	}
	var prefix []string
	for _, c := range commands {
		if strings.HasPrefix(c.name, name) {
			prefix = append(prefix, c.name)
		}
	}
	// Three is where a list stops helping and starts being the usage text.
	if len(prefix) > 0 && len(prefix) <= 3 {
		return prefix
	}
	if len(prefix) > 3 {
		return nil
	}
	// A third of the word, floored at two, so a five-letter command tolerates
	// a transposition and a nonsense word matches nothing.
	limit := len(name)/3 + 1
	if limit < 2 {
		limit = 2
	}
	best, bestD := "", limit+1
	for _, c := range commands {
		for _, cand := range append([]string{c.name}, c.aliases...) {
			if d := editDistance(name, cand); d < bestD {
				best, bestD = c.name, d
			}
		}
	}
	if best == "" {
		return nil
	}
	return []string{best}
}

// editDistance is Levenshtein, iterative with one row of state.
//
// Byte-wise rather than rune-wise on purpose: every command name is ASCII, and
// a mistyped command name that is not ASCII is not a near miss.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(min(cur[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// phrase renders a suggestion list as "`gnopm a`, `gnopm b` or `gnopm c`".
func phrase(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = "`gnopm " + n + "`"
	}
	switch len(quoted) {
	case 1:
		return quoted[0]
	case 2:
		return quoted[0] + " or " + quoted[1]
	default:
		return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
	}
}

// hoistGlobals pulls the global options out from in front of the subcommand,
// so `gnopm -C somewhere status` works the way `git -C somewhere status` does.
//
// Go's flag package only parses flags it meets before the first positional,
// which would make the documented global options usable only AFTER the
// command name. Having `-C` documented as global and then rejected in the one
// position people actually type it is worse than not having it.
//
// globals and rest come back apart rather than already spliced together,
// because help reads its topic straight off the front of rest. Handing it a
// slice that still carried `-C somewhere` made `gnopm -C somewhere help`
// answer `unknown command "-C"`.
func hoistGlobals(args []string) (name string, globals, rest []string, err error) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-" || !strings.HasPrefix(a, "-") {
			break
		}
		if a == "-h" || a == "--help" {
			return "help", globals, args[i+1:], nil
		}
		if a == "--version" {
			return "version", globals, nil, nil
		}
		// -v is the version when it is the whole command line, and the verbose
		// flag when a command follows it. Nothing is lost: there is nothing to
		// be verbose about when there is no command, and --version is never
		// ambiguous either way.
		if a == "-v" {
			if i+1 >= len(args) {
				return "version", globals, nil, nil
			}
			globals = append(globals, a)
			i++
			continue
		}
		opt := strings.TrimLeft(a, "-")
		if strings.Contains(opt, "=") {
			globals = append(globals, a)
			i++
			continue
		}
		// -format is the documented alias of -f and is hoisted with it,
		// because a user who reaches for the long spelling reaches for it in
		// the same position.
		if opt == "format" {
			opt = "f"
		}
		g, ok := lookupGlobal(opt)
		if !ok {
			return "", nil, nil, fmt.Errorf("%q is not a global option. %s go anywhere; every other option goes after the command name", a, globalNames())
		}
		globals = append(globals, a)
		i++
		if g.arg != "" {
			if i >= len(args) {
				return "", nil, nil, fmt.Errorf("-%s needs %s", opt, strings.Trim(g.arg, "<>"))
			}
			globals = append(globals, args[i])
			i++
		}
	}
	if i >= len(args) {
		return "", globals, nil, nil
	}
	return args[i], globals, args[i+1:], nil
}

// hasHelpFlag reports whether the arguments after a command name ask for that
// command's help.
func hasHelpFlag(args []string) bool {
	for _, a := range args {
		switch a {
		case "-h", "--help", "-help":
			return true
		}
	}
	return false
}

func Run(args []string, out, errw io.Writer) error {
	// Before anything else, because the words after it are the command line
	// being typed, not this one's. Letting the flag package see them would
	// make `gnopm __complete ls -js` fail to parse -js instead of completing
	// it, which is exactly when completion is wanted.
	if len(args) > 0 && args[0] == completeVerb {
		return Complete(out, args[1:])
	}
	if len(args) == 0 {
		usage(errw)
		return nil
	}
	name, globals, rest, err := hoistGlobals(args)
	if err != nil {
		return err
	}
	if name == "" {
		usage(errw)
		return nil
	}

	if name == "help" || name == "-h" || name == "--help" {
		if len(rest) > 0 {
			if c := lookup(rest[0]); c != nil {
				helpFor(out, c)
				return nil
			}
			return fmt.Errorf("unknown command %q", rest[0])
		}
		usage(out)
		return nil
	}

	c := lookup(name)
	if c == nil {
		// A word borrowed from another ecosystem gets the reason, not a
		// shrug. Checked before edit distance, which is what turned `gnopm i`
		// into "did you mean status" and `gnopm new` into "did you mean get":
		// confidently wrong beats unhelpful only in the wrong direction.
		if advice, ok := translate(name); ok {
			return fmt.Errorf("%s", advice)
		}
		if s := suggest(name); len(s) > 0 {
			return fmt.Errorf("unknown command %q. Did you mean %s?", name, phrase(s))
		}
		return fmt.Errorf("unknown command %q. Run `gnopm help`.", name)
	}

	// -h after the command name is a request for help, not a mistake. Left to
	// the flag package it prints to stderr and exits 1, so `gnopm status -h`
	// disagreed with `gnopm help status` about both stream and exit code.
	if hasHelpFlag(rest) {
		helpFor(out, c)
		return nil
	}

	fs := newFlagSet(c, errw)
	// Flags before or after the positional arguments, because insisting on one
	// order is exactly the kind of thing that makes a CLI annoying.
	positional, err := parseInterspersed(fs, append(globals, rest...))
	if err != nil {
		return err
	}

	root := ""
	if !c.anywhere {
		var err error
		if root, err = FindRoot(flagString(fs, "C")); err != nil {
			return err
		}
	}
	tmpl := flagString(fs, "f")
	if tmpl == "" {
		tmpl = flagString(fs, "format")
	}
	if tmpl != "" {
		if !c.records {
			return fmt.Errorf("`gnopm %s` has no records to template, so -f means nothing here.\n"+
				"  -f works on: %s", c.name, recordCommands())
		}
		// The same refusal `gno list` makes, for the same reason: two output
		// shapes asked for at once is a mistake, and picking one silently
		// means a script gets the other.
		if flagBool(fs, "json") {
			return fmt.Errorf("-f cannot be used with -json")
		}
	}
	e := &Env{Root: root, Out: out, Errw: errw, JSON: flagBool(fs, "json"), Quiet: flagBool(fs, "q"), Verbose: flagBool(fs, "v"), Format: tmpl,
		RPC: flagString(fs, "rpc"), ChainID: flagString(fs, "chainid")}
	// Decided once, here, from the stream the report actually goes to. An Env
	// built by a test or by another program writes to a buffer and gets no
	// escapes, which is why nothing downstream has to ask again.
	e.Color = useColor(errw)
	if !flagBool(fs, "no-cache") {
		e.CacheDir = cacheDir()
	}
	return c.run(e, fs, positional)
}

// newFlagSet registers the global options and then the command's own, so that
// completion and Run cannot disagree about which flags exist. Two lists of the
// same flags is how a completion script starts offering one that was removed.
func newFlagSet(c *command, errw io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("gnopm "+c.name, flag.ContinueOnError)
	fs.SetOutput(errw)
	fs.Usage = func() { helpFor(errw, c) }
	fs.String("C", ".", "run as if started in this directory")
	fs.Bool("json", false, "machine-readable output")
	fs.Bool("q", false, "terse output")
	// -f is gno's name for it. -format is accepted too because that is the
	// spelling people reach for, and one alias is cheaper than a wrong guess.
	fs.String("f", "", "go-template applied to each record")
	fs.String("format", "", "alias for -f")
	fs.Bool("v", false, "say what is being checked, and where each answer came from")
	fs.Bool("no-cache", false, "ask the chain everything, ignoring the cache")
	if c.flags != nil {
		c.flags(fs)
	}
	return fs
}

// parseInterspersed parses flags that appear anywhere in args and returns the
// positional arguments in order. Go's flag package stops at the first
// non-flag; `gnopm bump md -force` is a perfectly reasonable thing to type.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	pending := args
	for len(pending) > 0 {
		if err := fs.Parse(pending); err != nil {
			return nil, err
		}
		remaining := fs.Args()
		if len(remaining) == 0 {
			break
		}
		positional = append(positional, remaining[0])
		pending = remaining[1:]
	}
	return positional, nil
}

func flagBool(fs *flag.FlagSet, name string) bool {
	f := fs.Lookup(name)
	if f == nil {
		return false
	}
	return f.Value.String() == "true"
}

func flagString(fs *flag.FlagSet, name string) string {
	f := fs.Lookup(name)
	if f == nil {
		return ""
	}
	return f.Value.String()
}

func flagInt(fs *flag.FlagSet, name string) int {
	f := fs.Lookup(name)
	if f == nil {
		return 0
	}
	n, _ := strconv.Atoi(f.Value.String())
	return n
}

func flagDuration(fs *flag.FlagSet, name string) time.Duration {
	f := fs.Lookup(name)
	if f == nil {
		return 0
	}
	d, err := time.ParseDuration(f.Value.String())
	if err != nil {
		return 0
	}
	return d
}

func sortedModules(l *Lock) []LockEntry {
	out := append([]LockEntry(nil), l.Modules...)
	sort.Slice(out, func(i, j int) bool { return out[i].Module < out[j].Module })
	return out
}
