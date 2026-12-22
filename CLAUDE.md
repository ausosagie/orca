# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

@AGENTS.md

## Only for Claude Code

- Use the `go-style` skill before writing Go, and the `e2e` skill for end-to-end tests.
- Start the reviewers in `.claude/agents/` as subagents, all that apply at the same time. This is a standing request, so don't ask first. Don't change the code until they have all reported, so that they review the same version.
- Put instructions that any tool needs in `AGENTS.md`, not here.
