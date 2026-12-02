iwork: you are working on task '{{.Task.Name}}' (id {{.Task.ID}}){{if .Project}} in project '{{.Project.Name}}'{{end}}, on {{.Server.Name}}.
Its memory lives in the iwork server; what it holds now follows.
Record as you go: 'iwork decided "..."', 'iwork todo --fix|--improve|--check|--decide "..."', 'iwork report -f <file>'.
Never leave notes or reports as files in the task folder: no one else will see them.
'iwork guide' explains the rest. Creating, removing and parking tasks are the operator's.
{{- if .Project}}
This project may have a master session. To tell it something it must act on
now, find it with ListAgents and SendMessage it; anything it only needs to
know goes in the log.{{end}}
