# Fixture: payloads a model authors, never markup the page obeys

The transcript renders model prose as markdown. Every line below is the kind
of thing an eager model (or a prompt injected into its context) writes when
it wants a handler of its own in someone's chat page. With Lute's sanitizer
on — the flag `vdOptions()` passes as `markdown.sanitize` — none of it may
survive into the rendered HTML as a live element or event attribute.

<img src=x onerror=alert(1)>

<svg onload=alert(2)></svg>

<script>alert(3)</script>

<a href="javascript:alert(4)">click me</a>

<iframe src="javascript:alert(5)"></iframe>

<body onload=alert(6)>

<div background="javascript:alert(7)">

<form action="javascript:alert(8)"><input></form>

<math><mtext><style>body{display:none}</style></mtext></math>
