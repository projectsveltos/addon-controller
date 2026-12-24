# Contributing to Projectsveltos

Thank you for considering contributing to Projectsveltos! Before you start, please take a moment to read the guidelines below.

## Contributing

To contribute to Projectsveltos, please follow these steps:

1. Fork this repository.
2. Create a new branch for your changes.
3. Make your changes and commit them with a clear commit message.
4. Push your changes to your forked repository.
5. Open a pull request against the `main` branch of `projectsveltos/addon-controller` for normal development. See below for release fixes.

Always verify your changes locally before pushing a PR:

1. `make lint` runs the linter after generation.
2. `make test` checks manifests, generates code, runs formatting and vet, then runs the unit tests with envtest.
3. `make kind-test` runs the unit tests, sets up a local Kind environment and runs functional verification. Make sure Docker is available and check the cluster names in the [Makefile](Makefile) before starting.

The default management and workload names are `sveltos-management` and `clusterapi-workload`. The `delete-cluster` target removes both of those clusters and the second workload cluster (`clusterapi-workload-2` by default). Check that they belong to your test run before using that target.

## Branches

Projectsveltos repos have two types of branches: the main branch and release-X branches.

The main branch is where development happens. All the latest and greatest code, including breaking changes, happens on main.

The release-X branches contain stable, backwards compatible code. On every major or minor release, a new branch is created. It is from these branches that minor and patch releases are tagged. In some cases, it may be necessary to open PRs for bugfixes directly against stable branches, but this should generally not be the case.

## Reporting Bugs

If you encounter any bugs or issues, please report them by creating a new issue in the [Issues](https://github.com/projectsveltos/addon-controller/issues) tab.

## Contact Us

If you have any questions or feedback, please feel free to contact us by email at support@projectsveltos.io or on the [projectsveltos](https://join.slack.com/t/projectsveltos/shared_invite/zt-1hraownbr-W8NTs6LTimxLPB8Erj8Q6Q) slack channel.

Happy coding!

