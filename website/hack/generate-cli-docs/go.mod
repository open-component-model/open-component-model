// This module only keeps the generator out of the website module (website/go.mod).
// It has no requires on purpose: the generator is built inside an ocm v1 source
// tree at the release tag, with that release's go.mod and go.sum (see main.go and
// .github/workflows/website-v1-update-cli-docs.yaml). Do not add dependencies here.
module github.com/open-component-model/ocm-website/hack/generate-cli-docs
