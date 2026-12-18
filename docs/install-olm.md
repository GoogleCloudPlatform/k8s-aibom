# Building and testing the OLM bundle

Use the published `install.yaml` from the same release you are packaging.
It supplies both CRDs, the controller deployment and permissions, the
default configuration example, and the digest-pinned controller image.

```sh
gh release download v1.7.1 --repo GoogleCloudPlatform/k8s-aibom \
  --pattern install.yaml --dir /tmp/k8s-aibom-v1.7.1
make olm-bundle VERSION=v1.7.1 \
  OLM_INSTALL_MANIFEST=/tmp/k8s-aibom-v1.7.1/install.yaml
operator-sdk bundle validate ./dist/olm/bundle --select-optional suite=operatorframework
```

Run the SDK scorecard against a disposable Kubernetes cluster. It runs the
basic and OLM suites using the generated bundle's configuration.

```sh
operator-sdk scorecard ./dist/olm/bundle --namespace default --wait-time 120s
```

For an installation test, build `dist/olm/bundle` as a bundle image and push
it to a registry reachable from a test cluster with OLM installed. Deploy
it with `operator-sdk run bundle` and `--install-mode AllNamespaces`.
Use a cluster without a separate installation of k8s-aibom, since both
installations manage the same CRDs and observe the same workloads.

Check the ClusterServiceVersion and controller in the chosen operator
namespace. Label a namespace with an AI workload and inspect its inventory.

```sh
kubectl -n k8s-aibom-system get csv
kubectl -n k8s-aibom-system rollout status deployment/k8s-aibom --timeout=2m
kubectl label namespace my-ai-workloads aibom.k8saibom.dev/enabled=true
kubectl -n my-ai-workloads get aiboms
kubectl aibom summary -n my-ai-workloads
```

The controller uses its built-in defaults on a fresh install. To change
them, apply the generated `dist/olm/controllerconfig.yaml` and edit
`AIBOMControllerConfig/default`.
