// Site search for the Doks search modal (layouts/_partials/header/search-modal.html).
// Hugo renders this file as a template: `{{ .searchLimit }}` and the indexed field
// below are filled in at build time.

import Index from "flexsearch";

const $ = (selector) => document.querySelector(selector);

// Title and tag hits outrank plain content hits. FlexSearch returns one result
// list per field, in the order the fields are declared here, without comparable
// scores, so the declaration order is the ranking.
const index = new Index.Document({
    tokenize: "forward",
    document: {
        id: "id",
        index: [
            { field: "title", weight: 5 },
            { field: "tags", weight: 3 },
            { field: "{{ if site.Params.doks.indexSummary }}summary{{ else }}content{{ end }}", weight: 1 },
            { field: "date", tokenize: "strict", encode: false }
        ],
        store: ["title", "summary", "date", "permalink"]
    }
});

const limit = Number("{{ .searchLimit }}");

// Exactly one of the two status messages, or neither, is visible.
function setStatus(docs, term) {
    $(".search-no-recent").classList.toggle("d-none", docs.length > 0 || term !== "");
    $(".search-no-results").classList.toggle("d-none", docs.length > 0 || term === "");
    $(".query-no-results").textContent = term;
}

function render(docs, term) {
    setStatus(docs, term);
    const template = $("template").content;
    const list = document.createDocumentFragment();
    for (const doc of docs) {
        const entry = template.cloneNode(true);
        const link = entry.querySelector("a");
        link.href = doc.permalink;
        link.innerHTML = doc.title;
        entry.querySelector("time").textContent = doc.date;
        entry.querySelector(".content").innerHTML = doc.summary;
        list.appendChild(entry);
    }
    $(".search-results").replaceChildren(list);
}

// Flatten the per-field result lists into one list of documents, keeping each
// document at its first (best ranked) position.
function search(term) {
    const docs = new Map();
    for (const field of index.search({ query: term, enrich: true, limit })) {
        for (const hit of field.result) {
            if (!docs.has(hit.id)) {
                docs.set(hit.id, hit.doc);
            }
        }
    }
    return [...docs.values()];
}

function onQuery(event) {
    event.preventDefault();
    const term = $(".search-text").value.trim();
    render(search(term), term);
}

// The docs are built as one Hugo site per OCM version ("main", "0.19", ...)
// mounted under a prefix: "/" for the default version, "/<version>/" for the
// rest, and each has its own search-index.json. Hugo caches a rendered asset
// once per build, so a template cannot inject the fetch URL server-side.
// The custom header stamps the current version's home path into a
// data-attribute; read it here. Fall back to "/" (default version) when the
// attribute is missing, e.g. on pages that don't render the custom header.
function indexURL() {
    const home = $("header[data-version-home]")?.dataset.versionHome || "/";
    return `${home  }search-index.json`;
}

async function loadIndex() {
    $(".search-loading").classList.remove("d-none");
    const pages = await (await fetch(indexURL())).json();
    for (const page of pages) {
        index.add(page);
    }
}

const form = $(".search-form");
form.addEventListener("submit", onQuery);
form.addEventListener("input", onQuery);
loadIndex();
$(".search-loading").classList.add("d-none");
$(".search-input").classList.remove("d-none");
$(".search-text").focus();
