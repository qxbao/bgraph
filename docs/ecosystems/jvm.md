# JVM (Maven, Gradle, sbt and Mill)

bgraph selects JVM tests at Maven module, Gradle project, sbt subproject and Mill module granularity. Below the module
the JVM class graph is not a sound dependency relation on its own (reflection, `ServiceLoader`, annotation processors,
macros, component scanning, generated sources), so a whole module or subproject is the safe static unit; source-level
scanning of `.scala` and `.groovy` files adds intra- and cross-module package/type import chains, Spock test detection
and test-fixture path literals without risking silent misses. POMs, Gradle scripts, `build.sbt` and `build.mill` /
`build.sc` are read as text: build tools are never executed during static analysis.

## At a glance

| | |
|---|---|
| Granularity | One unit per Maven module, Gradle project, sbt subproject and Mill module |
| Unit ID format | `maven:<module dir>`: `maven:.`, `maven:core`. `gradle:<build dir><project path>`: `gradle::`, `gradle::core:api`, `gradle:backend:core`. `sbt:<build dir>:<project id>`: `sbt::` (unnamed single-project root), `sbt::core`, `sbt:backend:api`. `mill:<build dir>:<module path>`: `mill::core`, `mill::service:api`, `mill::` (whole-build fallback) |
| Runners | `maven` (`mvn` / `mvnw`), `gradle` (`gradle` / `gradlew`), `sbt` (`sbt`), `mill` (`mill` / `millw`) |
| Manifests/configs read | `pom.xml`, `.mvn/**`, `mvnw`; `settings.gradle(.kts)`, `build.gradle(.kts)`, `apply from:`, `buildSrc/`, `build-logic/`, included builds, `gradle.properties`, version catalogs (`*.versions.toml`), `gradlew`; `build.sbt`, subproject `*.sbt`, `project/build.properties`, `project/plugins.sbt`, `project/*.scala`, `.sbtopts`, `.jvmopts`; `build.mill`, `build.mill.scala`, `build.sc`, `.mill-version`, `mill` / `millw`; `.scala` (Scala 2 & 3) and `.groovy` (Groovy / Spock) packages, imports and test path literals |
| Lockfiles | None. Gradle dependency lockfiles (`gradle.lockfile`) and `gradle/verification-metadata.xml` are ordinary files of the project that owns them (see [lockfiles](../lockfiles.md)) |
| Dynamic layer | Optional per-test-class narrowing inside selected Maven/Gradle Java and Kotlin units, off by default; `sbt` / `mill` units and Maven/Gradle modules containing `.scala` or `.groovy` sources stay whole (see [Test units](#test-units) and [dynamic layer](../dynamic-layer.md)) |

## Supported layouts

- **Maven reactors.** Every `pom.xml` in the tree is a module, except POMs under `target/` of a module and POMs under `src/` of an
  enclosing module (test resources, invoker ITs, archetype templates), which are files of that module. `<modules>`, Maven 4
  `<subprojects>` and the modules of every profile (union) are followed, including entries that name another `.xml` file.
  A `pom`-packaging POM without `<modules>` still has the POMs of its subdirectories as modules.
- **Several reactors in one repository.** POMs connected by module lists and local parents form a component; a reactor in a
  subdirectory is scoped to its own directory.
- **Gradle builds.** Each `settings.gradle(.kts)` is a build. Projects come from `include(...)` (multi-line lists, with or
  without a leading colon; implied parent projects included), `includeFlat(...)` (sibling of the settings directory), literal
  `project(":x").projectDir = file(...)` / `File(settingsDir, ...)`, and literal renames
  (`project(":x").name = "y"`, `findProject(":x")?.name = "y"`: the path changes, the directory stays). Settings scripts applied
  with a literal `apply from:` are read too (three levels).
- **Standalone Gradle builds.** A `build.gradle(.kts)` outside every project of a settings-based build is a single-project build.
  Scripts under `buildSrc/` and under `src/` of an enclosing project (plugin test fixtures) are not builds.
- **Composite builds.** `includeBuild(...)` in settings: the included build's projects are units of their own (with their own
  build directory in the unit ID). Builds included inside `pluginManagement { }` are plugin builds; the others are library builds.
- **sbt builds.** Each root `build.sbt` (or `project/build.properties`) defines an sbt build; `<build>/project/**` is its
  meta-build (`project/plugins.sbt`, `project/*.scala`), never an independent user build. Subprojects are discovered from
  `lazy val foo = project`, `(project in file("..."))`, `project.in(file("..."))`, `Project("id", file("..."))` and `.withId(...)`
  in root `*.sbt` and `project/*.scala`. `.dependsOn(...)` (including configuration scopes like `% "test->test;compile->compile"`,
  `LocalProject("...")` and `LocalRootProject`) creates inter-project edges, whereas `.aggregate(...)` registers member projects
  without coupling unrelated siblings.
- **Mill builds.** Each `build.mill`, `build.mill.scala` or Mill `build.sc` defines a Mill build. Nested `object` definitions
  extending `*Module` (`ScalaModule`, `JavaModule`, `KotlinModule`, `SbtModule`, ...) become module units (`mill::core`,
  `mill::service:api`) with inter-module edges from `def moduleDeps = Seq(...)`. A module is a test unit only when it has
  nested test objects (`object test extends ScalaTests`, `object it ...`, any object extending a `*Tests` trait), and it runs
  each of them; a module without one still owns its files and is reached through `moduleDeps`. Builds using `Cross[...]`,
  `$file` imports, `package.mill` subfolder scripts or custom `millSourcePath` fail closed to a whole-build `mill::` unit
  (`__.test`).
- **sbt builds without a root `build.sbt`** (only `project/build.properties` and `project/*.scala`) run from the build root.
- **Mixed Maven + Gradle + sbt + Mill + other ecosystems** in one repository: each unit kind is handled independently, and
  root-level `sbt`/`Mill` projects skip subdirectories that hold another ecosystem's manifest (`package.json`, `Cargo.toml`,
  `pyproject.toml`, `go.mod`, ...) and no JVM files, so a frontend or polyglot change never selects JVM units and vice versa.
  Such a directory inside a module's source tree (`core/src/main/resources/webapp/package.json`, a JNI
  `src/main/native/CMakeLists.txt`) stays part of the module.

**File ownership.** A unit owns every file under its directory except:

- the directories of nested units (a nested module's files belong to it alone);
- build and IDE output: Maven `target/`, Gradle `build/` and `.gradle/`, sbt `target/` and `project/`, Mill `out/`, plus
  `.bsp/`, `.bloop/` and `.metals/`;
- foreign polyglot subtrees (for root `sbt` and `Mill` builds);
- `.git/` and `node_modules/`.

Files an **enclosing** unit keeps outside its `src/` (shared configuration, test data, script plugins in `gradle/`) are also
dependencies of every nested unit, because a nested module can read them through `../`. Build scripts of the enclosing unit,
documentation and harmless files (`LICENSE`, `.gitignore`, ...) are not shared. For a Maven module with packaging `pom` (it compiles nothing), its non-code files under `src/`
(checkstyle, license headers, assembly descriptors) are shared too.

## Test units

- One unit per Maven module, Gradle project, sbt subproject and Mill module. A Gradle project gets a unit when it has a build
  script or at least one file of its own; intermediate projects with no files are not units.
- Units carry `Eco = jvm`, `Runner = maven | gradle | sbt | mill`, `Project` = the module directory, `Package` = Maven
  `groupId:artifactId`, Gradle project path, sbt subproject ID or Mill module path.
- IDs: `maven:<dir>` (`.` for the repo root); `gradle:<build dir><path>`, `sbt:<build dir>:<project id>` and
  `mill:<build dir>:<module path>`, where `<build dir>` is empty for a build at the repo root.
- Test sources: files under `src/it/`, under `src/<set>/` whose name contains `test` in any case (`test`, `integrationTest`,
  Kotlin Multiplatform `jvmTest`, `commonTest`, Android `androidTest`, Scala `src/test/scala`, `src/test/scala-3`, Groovy
  `src/test/groovy`), except `src/testFixtures/`, and Groovy classes extending Spock's `Specification`. Mill modules keep their
  sources directly under `src/` (a package directory there is never a source set): their test sources are the module's test
  object directories (`test/**`, `it/**`, ...). Extensions: `.java`, `.kt`, `.kts`, `.groovy`, `.scala`, `.gradle`, `.clj`.

**Per-class narrowing (dynamic layer).** Optional and off by default (`[dynamic_layer] ecosystems = ["jvm"]` in
[bgraph.toml](../configuration.md), or `--dynamic`). `bgraph record --eco jvm` runs each Maven/Gradle test class in a fresh JVM
with a Java agent and records the classes and files it loaded; a later selection may then run only the test classes of a selected
unit whose record reaches a changed file (sub-unit IDs `<unit ID>#<class>`, e.g. `maven:core#com.ex.FooTest`). It applies only
when every changed file is a modified `.java`/`.kt` file of a compiled source root (or an unclaimed documentation file), no
constant changed, and the build does not use Lombok. `sbt` and `Mill` units are skipped during recording, and Maven/Gradle modules
containing `.scala` or `.groovy` sources stay whole under narrowing so ScalaTest and Spock suites are never skipped. See
[dynamic layer](../dynamic-layer.md).

## What a unit depends on

**Every unit**

- every file it owns (any kind: a resource, SQL file or other non-code file selects the module);
- shared files of enclosing units (see above);
- **Scala and Groovy package/type imports** (`.scala` for Scala 2 & 3 including chained/braced `package`, `_root_`, selector
  braces `import a.{B, C => D, _}`, `given` and `export`; `.groovy` including `import static`, `'''...'''`, `"""..."""`,
  `/slashy/` and `$/dollar-slashy/$` literals, and Spock `Specification` suites), connecting files within a module and across
  reachable upstream modules;
- files and directories named by **string literals of its test sources** (`.java`, `.kt`, `.groovy`, `.scala` under test source
  sets, `src/testFixtures` and Mill test object directories) that it does not own, resolved against the module directory and against a Gradle
  `test { workingDir = rootDir }` or literal directory. Literals inside nested Scala `/* /* ... */ */` comments, Scala symbol
  literals (`'sym`), interpolated `$` / GString expressions and regex literals are ignored.

**Maven**

- the unit of every reactor module it references by coordinates: `<dependency>` of any scope, type or classifier (`test-jar`),
  BOM imports (`<dependencyManagement>` with `<scope>import</scope>`), `<plugin>` and the plugin's own `<dependencies>`, build
  `<extension>`, any other element with `groupId`/`artifactId` children (`annotationProcessorPaths`, dependency-plugin
  `<artifactItem>`, ...) and `groupId:artifactId[:...]` texts in plugin configuration;
- its **local parent chain**: the parent POM files, and the references they declare (`<dependencies>`, `<build><plugins>`,
  `<extensions>`; not `<pluginManagement>`), interpolated in the child as in the effective POM;
- **property interpolation** and relative/wildcard plugin paths in its POM chain.

**Gradle**

- the unit of every project a script references (`project(":x")`, `findProject`, `evaluationDependsOn`, `rootProject`,
  `projects.x.y`, `testFixtures(...)`, `platform(...)`, `enforcedPlatform(...)`, string task paths `":x:jar"`);
- references inside `allprojects`, `subprojects`, `project(":x") { }`, `configure(...)`, `ext` / `extra`, settings scripts,
  `apply from:`, `buildSrc/`, `build-logic/` and composite `includeBuild` builds.

**sbt and Mill**

- **sbt**: every project named in `.dependsOn(...)` (direct `val` identifier, `%` configuration mapping, `LocalProject("id")`,
  `LocalRootProject`) on `build.sbt`, `project/*.scala` or a subproject's local `build.sbt`.
- **Mill**: every module named in `def moduleDeps = Seq(...)` (including nested `foo.bar` module paths).

## Changes to manifests, configuration and lockfiles

| Change | Effect |
|---|---|
| A file under any `.mvn/` directory, `mvnw`, `mvnw.cmd` | `global_input`, build scope of that Maven reactor |
| `pom.xml` of a leaf module | No widening: the module and its dependents through the graph |
| Root/shared POM: only `<version>` / `<parent><version>` or comments/formatting | No widening |
| Root/shared POM: any other change, profile `<modules>`, or remote parent change | `manifest_changed`, reactor or mid-level POM scope |
| Gradle settings script or root build script | `manifest_changed`, Gradle build scope |
| Gradle `buildSrc/`, `build-logic/`, wrapper, `gradle.properties` | `global_input`, Gradle build scope |
| Gradle version catalogs (`gradle/libs.versions.toml`, statically mapped `*.versions.toml`) | Structural alias diff (`[versions]`/`[libraries]`/`[bundles]`/`[plugins]`): `manifest_changed` on referencing subprojects + `project()` dependents; unused/comment-only edits select nothing; `buildSrc`/`build-logic`, `versionCatalogs.named`, dynamic/bare access, or parse errors fail closed to `global_input` (Gradle build scope) |
| Root `build.sbt`, `project/plugins.sbt`, `project/*.sbt`, `project/*.scala`: comment/whitespace only | No widening |
| Root `build.sbt`, `project/plugins.sbt`, `project/*.sbt`, `project/*.scala`: any token change | `manifest_changed` (`Eco = jvm`), sbt build scope |
| `project/build.properties`, `.sbtopts`, `.jvmopts` | `global_input` (`Eco = jvm`), sbt build scope |
| Leaf subproject `sub/build.sbt` (in a static sbt build) | No widening: the subproject and its dependents through the graph |
| Mill `build.mill`, `build.mill.scala`, `build.sc`, `package.mill` (non-comment change) | `manifest_changed` (`Eco = jvm`), Mill build scope |
| `.mill-version`, `.config/mill-version`, `mill`, `millw`, `mill.bat` | `global_input` (`Eco = jvm`), Mill build scope |
| `.java-version`, `.sdkmanrc`, `.tool-versions`, CI files and other entries of the global table | `full`, `global_input` (see [architecture](../architecture.md)) |

## Unresolved and uncertain constructs

| Construct | Effect |
|---|---|
| Gradle settings that hide the project list or layout (`include` in a loop, computed rename, `setProjectDir`, unreadable settings) | Unresolved (`dynamic_import`) at `full` tier within the build scope |
| sbt build with computed subprojects (`Project(...)` in a loop/def, non-literal `in(file(...))`, `crossProject`, `projectMatrix`, undeclared subproject `build.sbt`, unresolved `.dependsOn`/`.aggregate` identifier, untokenizable script) | Unresolved (`dynamic_import`) at `full` tier within the sbt build scope, plus a whole-build `sbt::` fallback unit when needed |
| Mill build using `Cross[...]`, `$file` imports, `package.mill` subfolder scripts, custom `millSourcePath` or untokenizable script | Unresolved (`dynamic_import`) at `full` tier within the Mill build scope, with a whole-build `mill::` (`__.test`) unit |
| `.scala` or `.groovy` file with an unterminated comment or string literal | Unresolved (`uncertain_scan`) at `module` tier on the owning unit's directory |
| Maven coordinate or source directory with an undefined property, two module POMs in one directory, unreadable POM | Fail-closed edges or `unknown_import` widening (see Maven rules above) |
| Stray `.scala` or `.groovy` file in a repository with no Maven, Gradle, sbt or Mill build | Left to the general rules (never widened by the JVM analyzer) |

## Running the selection

`bgraph command` groups the selected units by build and runner (`maven`, `gradle`, `sbt`, `mill`) and runs each command in that
build's directory.

**Maven** (two steps):

```sh
./mvnw -pl app,core -am -DskipTests install
./mvnw -pl app,core verify
```

**Gradle** (one task per project, root project as `:test`):

```sh
./gradlew :app:test :core:test
```

**sbt** (one `<subproject>/test` task per selected subproject, or `sbt test` for a single-project or whole build):

```sh
sbt api/test core/test
```

**Mill** (one `<module>.<test object>` target per test object of each selected module, or `__.test` for a whole build; uses
`./mill` or `./millw` when present):

```sh
./millw app.it + app.test + core.test
```

`[runner_args]` (`sbt`, `mill`) go before the tasks and `[runner_env]` sets the environment of the command. Long task lists in
Gradle, sbt and Mill are split into batches below the 8000-character command-line limit. Scope `none` emits no
command; `full` emits no selective command.

## Known gaps and over-selection

- **Paths built at run time** in tests (`"../" + name`, `System.getProperty`, `Paths.get` with variables) and non-literal test
  working directories are not seen; only static literal paths are.
- `sbt` builds using `sbt-crossproject` (`crossProject`) or `sbt-projectmatrix` (`projectMatrix`), and Mill builds using `Cross[...]`
  or multi-file `package.mill` scripts, widen conservatively to the whole build.
- Granularity is the module/subproject: any source change in a module selects all of its tests and every downstream module.
- Per-class dynamic narrowing supports Maven and Gradle Java/Kotlin modules; `sbt` and `Mill` builds and modules containing
  `.scala` or `.groovy` sources stay whole.

## See also

- [Architecture](../architecture.md): tiers, widening reasons, unresolved imports, the global table
- [Configuration](../configuration.md): `bgraph.toml` rules and `[dynamic_layer]`
- [Lockfiles](../lockfiles.md)
- [CLI](../cli.md): `bgraph affected`, `explain`, `command`, `record`
- [Dynamic layer](../dynamic-layer.md)
- [.NET](dotnet.md)
