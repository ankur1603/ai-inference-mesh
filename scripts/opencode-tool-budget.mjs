const readLines = 80
const outputBytes = 4096
const noticeBytes = 256
const boundedTools = new Set(["read", "grep", "glob", "bash", "shell"])
const encoder = new TextEncoder()

export const MeshToolBudget = async () => ({
  "tool.execute.before": async (input, output) => {
    if (input.tool === "read") {
      output.args.limit = Math.min(output.args.limit ?? readLines, readLines)
    }
  },
  "tool.execute.after": async (input, result) => {
    if (!boundedTools.has(input.tool) || typeof result.output !== "string") return
    const bytes = encoder.encode(result.output)
    if (bytes.length <= outputBytes) return

    const excerpt = new TextDecoder().decode(bytes.subarray(0, outputBytes - noticeBytes), { stream: true })
    const newline = excerpt.lastIndexOf("\n")
    const visible = newline > 0 ? excerpt.slice(0, newline) : excerpt
    let continuation = "Narrow the command or search to retrieve the relevant details."
    if (input.tool === "read") {
      const lines = [...visible.matchAll(/^(\d+):/gm)]
      const lastLine = lines.at(-1)
      continuation = lastLine
        ? `To continue reading this file, use offset ${Number(lastLine[1]) + 1} and a smaller limit.`
        : "Use a narrower read or grep to retrieve the remaining details."
    }
    result.output = `${visible}\n\n[Output truncated before sending to the model. ${continuation}]`
  },
})
