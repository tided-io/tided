package attach

// Rules is the block `tided agent rules` prints for an instruction file (AGENTS.md, CLAUDE.md,
// GEMINI.md). It says what to do and when.
const Rules = `## Reading web pages with TIDED

When a task needs the content of a web page, read it through TIDED:

- With the ` + "`tided_fetch`" + ` tool in the session, call it with the ` + "`url`" + `.
- From a shell, run ` + "`tided fetch '<url>' -auto`" + `. The page text arrives on stdout and one typed line on stderr.
- When ` + "`curl`, `wget`" + ` or a web fetch came back with ` + "`403`, `429`" + `, a challenge page or a page of scripts, make the same call with the same URL.
- The answer carries ` + "`outcome`, `reason` and `next`" + `. Follow ` + "`next`: `done`" + ` means use the text; ` + "`wait`" + ` is the site asking for a pause, so for ` + "`retry_after_s`" + ` of 30 or less wait that long and make the call once more, and for a longer pause report it; ` + "`stop`" + ` is the site's own answer, so report it and use another source.
- Sources TIDED already keeps are read with ` + "`tided_list`, `tided_grep` and `tided_read`" + `.

The ` + "`tided-fetch`" + ` skill has the step for every ` + "`next`" + ` value.
`
