---
title: Overview
nav_order: 1
---

# k8s-aibom

k8s-aibom makes the AI identity of every workload a Kubernetes-native fact, derived rather than declared. An unprivileged Kubernetes controller reads which model, runtime, agent framework and provider each workload runs, with evidence and a confidence grade, and serves it as one CycloneDX 1.6 ML-BOM per workload, with evidence and a confidence tier on every attribute.

Runs on any conformant Kubernetes cluster: GKE, EKS, AKS, OpenShift and on-prem. Nothing in the controller depends on Google Cloud; the Cloud Storage sink is optional.

- **Source, install and quickstart:** [github.com/GoogleCloudPlatform/k8s-aibom](https://github.com/GoogleCloudPlatform/k8s-aibom)
- **Releases:** [github.com/GoogleCloudPlatform/k8s-aibom/releases](https://github.com/GoogleCloudPlatform/k8s-aibom/releases)
- **Overview deck:** [deck/](deck/)

## Using it

- [Install on EKS, AKS and other conformant clusters](install-eks-aks.md)
- [Building from source](building-from-source.md)
- [Compatibility](compatibility.md)
- [Migration to v1beta1](migration-v1beta1.md)
- [Incident response with `kubectl aibom`](incident-response.md)
- [Policy cookbook (Kyverno, Gatekeeper)](policy-cookbook.md)
- [Dependency-Track integration](integrations/dependency-track.md)
- [GUAC integration](integrations/guac.md)
- [Webhook sink protocol](webhook-sink-protocol.md)

## How it decides

- [Scraper heuristics](scraper-heuristics.md)
- [Contributing a detection pattern](contributing-a-pattern.md)
- [CycloneDX property taxonomy](cyclonedx-property-taxonomy.md)
- [Schema divergences](schema-divergences.md)
- [External CRD versions](external-crd-versions.md)

## Trust

- [Security model](security-model.md)
- [Threat model](threat-model.md)
- [Quality baseline](quality-baseline.md)
- [Evidence notes](https://github.com/GoogleCloudPlatform/k8s-aibom/tree/main/docs/evidence) from real-cluster validation and downstream requalification

## Project

- [Design documents](https://github.com/GoogleCloudPlatform/k8s-aibom/tree/main/docs/design)
- [Roadmap](roadmap.md)
- [Merge criteria](merge-criteria.md)
- [Release checklist](release-checklist.md)
- [Adopters](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/ADOPTERS.md)
