"use strict";

const PAGE_SIZE = 10;
const MAX_WINDOW = 10000;
const SNIPPET = 300;
const OPEN = "\uE000";
const CLOSE = "\uE001";
const $ = (id) => document.getElementById(id);

let indexes = [];
let fields = {};
let terms = {};
let ranges = {};
let from = 0;
let pending = null;
let timer = 0;

function element(tag, properties, ...children) {
  const node = Object.assign(document.createElement(tag), properties);
  node.append(...children);
  return node;
}

function showError(error) {
  $("error").textContent = error ? error.message : "";
  $("error").hidden = !error;
}

async function api(method, path, body, signal) {
  const response = await fetch(path, { method, body, signal });
  const data = await response.json();
  if (!response.ok) {
    throw Object.assign(new Error(data.error.reason), { status: response.status });
  }
  return data;
}

function namesOf(type) {
  return Object.keys(fields).filter((name) => fields[name].type === type);
}

async function loadIndexes(selected) {
  indexes = (await api("GET", "/_indexes")).indexes;
  $("empty").hidden = indexes.length > 0;
  $("app").hidden = indexes.length === 0;
  $("index").replaceChildren(...indexes.map((ix) => new Option(ix.name)));
  $("index").parentElement.hidden = indexes.length === 0;
  if (indexes.length > 0) {
    $("index").value = selected || indexes[0].name;
    selectIndex();
  }
}

function selectIndex() {
  const ix = indexes.find((candidate) => candidate.name === $("index").value);
  fields = ix.mappings.properties;
  terms = {};
  ranges = {};
  from = 0;
  $("index-info").textContent = `${plural(ix.docs, "document")}, ${plural(ix.shards, "shard")}`;
  const options = [new Option("Best match", "")];
  for (const name of [...namesOf("number"), ...namesOf("keyword")]) {
    options.push(new Option(`${name}, ascending`, JSON.stringify([{ [name]: "asc" }])));
    options.push(new Option(`${name}, descending`, JSON.stringify([{ [name]: "desc" }])));
  }
  $("sort").replaceChildren(...options);
  buildFilters();
  search();
}

function plural(count, noun) {
  return `${count.toLocaleString("en")} ${noun}${count === 1 ? "" : "s"}`;
}

function buildFilters() {
  const groups = namesOf("keyword").map((name) => {
    const list = element("div", {});
    list.dataset.terms = name;
    return element("div", { className: "filter" }, element("h3", { textContent: name }), list);
  });
  for (const name of namesOf("number")) {
    const bounds = [["gte", "minimum"], ["lte", "maximum"]].map(([bound, label]) => {
      const input = element("input", { type: "number", step: "any", ariaLabel: `${name} ${label}` });
      input.dataset.range = name;
      input.dataset.bound = bound;
      input.addEventListener("input", () => {
        ranges[name] = { ...ranges[name] };
        if (input.value === "") {
          delete ranges[name][bound];
        } else {
          ranges[name][bound] = Number(input.value);
        }
        restart();
      });
      return input;
    });
    groups.push(element("div", { className: "filter" }, element("h3", { textContent: name }), element("div", { className: "range" }, ...bounds)));
  }
  $("filters").replaceChildren(...groups);
}

function buildRequest() {
  const text = $("text").value.trim();
  const mode = $("mode").value;
  $("typos").disabled = mode === "phrase";
  const request = { from, size: PAGE_SIZE };
  const bool = {};
  if (text !== "") {
    bool.must = {
      bool: {
        should: [...namesOf("text"), ...namesOf("keyword")].flatMap((name) => {
          if (mode === "phrase") {
            return [{ match_phrase: { [name]: text } }];
          }
          const options = { query: text, operator: mode === "all" ? "and" : "or" };
          if ($("typos").checked) {
            options.fuzziness = "auto";
          }
          return [{ match: { [name]: options } }, { match_bool_prefix: { [name]: options } }];
        }),
      },
    };
  }
  const filter = Object.entries(terms).map(([name, value]) => ({ term: { [name]: value } }));
  for (const [name, bounds] of Object.entries(ranges)) {
    if (Object.keys(bounds).length > 0) {
      filter.push({ range: { [name]: bounds } });
    }
  }
  if (filter.length > 0) {
    bool.filter = filter;
  }
  if (Object.keys(bool).length > 0) {
    request.query = { bool };
  }
  if ($("sort").value !== "") {
    request.sort = JSON.parse($("sort").value);
  }
  const aggs = {};
  for (const name of namesOf("keyword")) {
    aggs[name] = { terms: { field: name, size: 8 } };
  }
  for (const name of namesOf("number")) {
    aggs[name] = { stats: { field: name } };
  }
  if (Object.keys(aggs).length > 0) {
    request.aggs = aggs;
  }
  if (text !== "" && namesOf("text").length > 0) {
    request.highlight = {
      fields: Object.fromEntries(namesOf("text").map((name) => [name, {}])),
      pre_tag: OPEN,
      post_tag: CLOSE,
    };
  }
  return request;
}

async function search() {
  clearTimeout(timer);
  if (pending) {
    pending.abort();
  }
  const current = new AbortController();
  pending = current;
  const request = buildRequest();
  $("request").textContent = `POST /${$("index").value}/_search\n${JSON.stringify(request, null, 2)}`
    .replaceAll(OPEN, "\\ue000")
    .replaceAll(CLOSE, "\\ue001");
  try {
    const response = await api("POST", `/${$("index").value}/_search`, JSON.stringify(request), current.signal);
    showError(null);
    render(response, request);
  } catch (error) {
    if (error.name !== "AbortError") {
      showError(error);
    }
  }
}

function restart() {
  from = 0;
  clearTimeout(timer);
  timer = setTimeout(search, 120);
}

function render(response, request) {
  const { total, hits } = response.hits;
  $("summary").textContent = total === 0
    ? "Nothing matches. Try fewer words or remove a filter."
    : `${plural(total, "result")} in ${response.took === 0 ? "less than 1" : response.took} ms`;
  $("hits").replaceChildren(...hits.map((hit) => renderHit(hit, Boolean(request.query && request.query.bool.must))));
  const last = Math.ceil(Math.min(total, MAX_WINDOW) / PAGE_SIZE);
  $("pages").hidden = last <= 1;
  $("page").textContent = `Page ${request.from / PAGE_SIZE + 1} of ${last.toLocaleString("en")}`;
  $("previous").disabled = request.from === 0;
  $("next").disabled = request.from / PAGE_SIZE + 1 >= last;
  renderFilters(response.aggregations || {});
}

function renderHit(hit, scored) {
  const source = hit._source;
  const present = Object.keys(source).filter((name) => source[name] !== null);
  const texts = present.filter((name) => fields[name].type === "text");
  const title = ["title", "name"].find((name) => texts.includes(name)) || texts[0];
  const textOf = (name) => (hit.highlight && hit.highlight[name]) || source[name];
  const heading = element("h2", {}, ...(title ? marked(textOf(title)) : [hit._id]));
  const top = element("div", { className: "top" }, heading);
  if (scored) {
    top.append(element("span", { className: "score", textContent: `score ${hit._score.toFixed(3)}` }));
  }
  const item = element("li", {}, top);
  for (const name of texts) {
    if (name !== title) {
      item.append(element("p", { className: "body" }, ...marked(textOf(name))));
    }
  }
  const values = present.filter((name) => fields[name].type !== "text");
  item.append(element("p", { className: "fields" }, ...values.map((name) => (
    element("span", {}, `${name} `, element("b", { textContent: source[name] }))
  ))));
  return item;
}

function marked(text) {
  let start = 0;
  let end = text.length;
  if (text.length > SNIPPET) {
    start = Math.max(0, text.indexOf(OPEN) - 80);
    end = start + SNIPPET;
  }
  const nodes = text.slice(start, end).split(OPEN).flatMap((part, i) => {
    if (i === 0) {
      return [part];
    }
    const [inside, ...outside] = part.split(CLOSE);
    return [element("mark", { textContent: inside }), outside.join("")];
  });
  return [start > 0 ? "… " : "", ...nodes, end < text.length ? " …" : ""];
}

function renderFilters(aggregations) {
  for (const list of document.querySelectorAll("[data-terms]")) {
    const name = list.dataset.terms;
    const buckets = [...aggregations[name].buckets];
    if (Object.hasOwn(terms, name) && !buckets.some((bucket) => bucket.key === terms[name])) {
      buckets.unshift({ key: terms[name], doc_count: 0 });
    }
    list.replaceChildren(...buckets.map((bucket) => {
      const count = element("span", { className: "count", textContent: bucket.doc_count.toLocaleString("en") });
      const button = element("button", { type: "button", ariaPressed: String(terms[name] === bucket.key) }, bucket.key || "(empty)", count);
      button.addEventListener("click", () => {
        if (terms[name] === bucket.key) {
          delete terms[name];
        } else {
          terms[name] = bucket.key;
        }
        from = 0;
        search();
      });
      return button;
    }));
  }
  for (const input of document.querySelectorAll("[data-range]")) {
    const value = aggregations[input.dataset.range][input.dataset.bound === "gte" ? "min" : "max"];
    input.placeholder = value === null ? "" : value;
  }
}

async function loadSample() {
  $("load-sample").disabled = true;
  try {
    const sample = await (await fetch("/_ui/sample.ndjson")).text();
    const properties = {
      title: { type: "text" },
      description: { type: "text" },
      category: { type: "keyword" },
      brand: { type: "keyword" },
      price: { type: "number" },
    };
    try {
      await api("PUT", "/demo", JSON.stringify({ settings: { shards: 2 }, mappings: { properties } }));
    } catch (error) {
      if (error.status !== 409) {
        throw error;
      }
    }
    const result = await api("POST", "/demo/_bulk", sample);
    if (result.errors) {
      throw new Error("Some sample documents could not be indexed.");
    }
    showError(null);
    await loadIndexes("demo");
  } catch (error) {
    showError(error);
  }
  $("load-sample").disabled = false;
}

function turnPage(step) {
  from += step * PAGE_SIZE;
  search();
  window.scrollTo(0, 0);
}

$("index").addEventListener("change", selectIndex);
$("text").addEventListener("input", restart);
$("mode").addEventListener("change", restart);
$("sort").addEventListener("change", restart);
$("typos").addEventListener("change", restart);
$("form").addEventListener("submit", (event) => {
  event.preventDefault();
  from = 0;
  search();
});
$("previous").addEventListener("click", () => turnPage(-1));
$("next").addEventListener("click", () => turnPage(1));
$("load-sample").addEventListener("click", loadSample);
loadIndexes().catch(showError);
