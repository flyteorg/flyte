# Executor

The Executor is a Kubernetes operator that manages the execution of Flyte tasks in the data plane. Built using the Kubernetes Operator pattern with `controller-runtime`, it watches and reconciles `TaskAction` custom resources to orchestrate task execution.

## Description

The Executor controller is responsible for:
- **Monitoring TaskAction CRs**: Watches for TaskAction resources created in the Kubernetes cluster
- **Task Execution**: Executes tasks based on the specifications defined in TaskAction resources
- **State Management**: Reports task execution state to the State Service
- **Lifecycle Management**: Manages the full lifecycle of task execution from queued to completed/failed states

The executor uses conditions to track task progress:
- `Progressing`: Indicates active execution (reasons: Queued, Initializing, Executing)
- `Succeeded`: Task completed successfully
- `Failed`: Task execution failed

## Resource Quota Admission

When Kubernetes rejects resource creation with `Forbidden: exceeded quota`, the
executor fails permanently with `QuotaRequestExceedsHardLimit` if a reported
request or limit exceeds its hard quota. Otherwise, it reports
`WAITING_FOR_RESOURCES` and retries admission on reconciliation (every 10 seconds
by default). Waiting does not consume user/system retries or start the
execution-timeout clock. The full admission message is logged; the reported reason
names only the quota and the resources over it. Other Forbidden responses retain
their existing handling.

Waiting is bounded by the task's queued timeout (`TaskMetadata.timeouts.queued_timeout`),
which persists across executor restarts. When it fires while the task is waiting for
resources, the task fails without retrying, since another attempt would wait for the
same resources. Without a queued timeout, the task waits until quota is available or
it is aborted.

Only quantities reported by admission are compared; missing or malformed values
fall back to waiting. Requests equal to a hard limit can also wait. This does not
reserve capacity or change node scheduling. Leave quota headroom for child tasks:
parent pods still consume resources while waiting for them.

To keep waiting tasks from sending a rejected `Create` each on every reconcile, a
quota rejection also starts a backoff for the namespace. While it lasts, a pod that
requests at least as much of an exceeded resource as a pod already rejected there
waits without calling the API server; smaller pods still try, so freed quota gets
used. The first backoff is `plugins.k8s.quota-backoff.base-delay` (2s) and doubles
each time it ends in another rejection, up to `plugins.k8s.quota-backoff.max-delay`
(20s). Any pod admitted in the namespace ends it. A zero base delay turns it off.
The backoff is kept in memory and applies to pods only.

### Resource-Pressure Regression Tests

From the repository root, run the admission, scheduling and configuration tests.
Controller tests additionally require local envtest binaries:

```sh
go test ./executor/pkg/plugin/... ./flyteplugins/go/tasks/pluginmachinery/flytek8s/... -count=1
KUBEBUILDER_ASSETS=/path/to/envtest go test ./executor/pkg/controller -run '^TestControllers$' -ginkgo.focus='quota admission' -count=1
```

Coverage includes hard-cap failures, temporary contention, parsing, queued
timeout, recovery and cancellation. Scheduling cases are synthetic;
no shared cluster or quota changes are required.

## Getting Started

### Prerequisites
- go version v1.27.5+
- docker version 17.03+.
- kubectl version v1.11.3+.
- Access to a Kubernetes v1.11.3+ cluster.

### To Deploy on the cluster
**Build and push your image to the location specified by `IMG`:**

```sh
make docker-build docker-push IMG=<some-registry>/executor:tag
```

**NOTE:** This image ought to be published in the personal registry you specified.
And it is required to have access to pull the image from the working environment.
Make sure you have the proper permission to the registry if the above commands don’t work.

**Install the CRDs into the cluster:**

```sh
make install
```

**Deploy the Manager to the cluster with the image specified by `IMG`:**

```sh
make deploy IMG=<some-registry>/executor:tag
```

> **NOTE**: If you encounter RBAC errors, you may need to grant yourself cluster-admin
privileges or be logged in as admin.

**Create instances of your solution**
You can apply the samples (examples) from the config/sample:

```sh
kubectl apply -k config/samples/
```

>**NOTE**: Ensure that the samples has default values to test it out.

### To Uninstall
**Delete the instances (CRs) from the cluster:**

```sh
kubectl delete -k config/samples/
```

**Delete the APIs(CRDs) from the cluster:**

```sh
make uninstall
```

**UnDeploy the controller from the cluster:**

```sh
make undeploy
```

## Project Distribution

Following the options to release and provide this solution to the users.

### By providing a bundle with all YAML files

1. Build the installer for the image built and published in the registry:

```sh
make build-installer IMG=<some-registry>/executor:tag
```

**NOTE:** The makefile target mentioned above generates an 'install.yaml'
file in the dist directory. This file contains all the resources built
with Kustomize, which are necessary to install this project without its
dependencies.

2. Using the installer

Users can just run 'kubectl apply -f <URL for YAML BUNDLE>' to install
the project, i.e.:

```sh
kubectl apply -f https://raw.githubusercontent.com/<org>/executor/<tag or branch>/dist/install.yaml
```

### By providing a Helm Chart

1. Build the chart using the optional helm plugin

```sh
kubebuilder edit --plugins=helm/v1-alpha
```

2. See that a chart was generated under 'dist/chart', and users
can obtain this solution from there.

**NOTE:** If you change the project, you need to update the Helm Chart
using the same command above to sync the latest changes. Furthermore,
if you create webhooks, you need to use the above command with
the '--force' flag and manually ensure that any custom configuration
previously added to 'dist/chart/values.yaml' or 'dist/chart/manager/manager.yaml'
is manually re-applied afterwards.


## Contributing

Please read our [CONTRIBUTING](../CONTRIBUTING.md) guide before making a pull request. Refer to our
[DEVELOPMENT.md](DEVELOPMENT.md) to build and run tests for executor locally.

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
