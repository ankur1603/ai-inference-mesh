"""Local-only round trip with two independent open-source agent runners."""
import asyncio
import os
import sys

os.environ["PYDANTIC_AI_NO_VERSION_CHECK"] = "1"
os.environ["PYDANTIC_AI_NO_BANNER"] = "1"

from agents import Agent, Runner, OpenAIChatCompletionsModel, function_tool, set_tracing_disabled
from openai import AsyncOpenAI
from pydantic_ai import Agent as PydanticAgent
from pydantic_ai.models.openai import OpenAIChatModel
from pydantic_ai.providers.openai import OpenAIProvider

set_tracing_disabled(True)
calls = []
prompt = "Call read_fixture with path README.md. Reply with only the exact string returned."


def read_fixture(path: str) -> str:
    """Read the test fixture by name."""
    assert path == "README.md", path
    calls.append(path)
    return "fixture_753"


async def main():
    async with AsyncOpenAI(base_url=sys.argv[1], api_key="local-test", max_retries=0, timeout=60) as client:
        model = OpenAIChatModel("test-model", provider=OpenAIProvider(openai_client=client))
        agent = PydanticAgent(model, tools=[read_fixture])
        result = await agent.run(prompt)
        assert result.output.strip() == "fixture_753" and len(calls) == 1, result.output
        print("Pydantic AI passed", flush=True)
        async with agent.run_stream(prompt) as result:
            assert (await result.get_output()).strip() == "fixture_753"
        assert len(calls) == 2, calls
        print("Pydantic AI streaming passed", flush=True)
        model = OpenAIChatCompletionsModel(model="test-model", openai_client=client)
        agent = Agent(name="local", model=model, tools=[function_tool(read_fixture)])
        stream = Runner.run_streamed(agent, input=prompt, max_turns=3)
        async for _ in stream.stream_events():
            pass
        assert stream.final_output.strip() == "fixture_753" and len(calls) == 3, stream.final_output
        print("OpenAI Agents SDK streaming passed")


asyncio.run(main())
