"""Explicit, session-scoped tools for app assistants and browser agents."""

from ._agui import AGUIChat
from ._analytics import Analytics, analytical_result, read_report_snapshot
from ._bedrock import BedrockChat
from ._charts import ChartData
from ._chat import ChatAgent
from ._core import AgentTool, ToolError, ToolRegistry
from ._openai import OpenAIChat
from ._shiny import agent_dependency, agent_view_output, chat_dependency, register
from ._usage import UsageRecord
from ._views import AgentView

# Protocol-oriented public name; retain the original class identity and API.
ResponsesChat = OpenAIChat

__version__ = "0.5.5"
__all__ = [
    "AGUIChat",
    "Analytics",
    "AgentTool",
    "AgentView",
    "BedrockChat",
    "ChartData",
    "ChatAgent",
    "OpenAIChat",
    "ResponsesChat",
    "ToolError",
    "ToolRegistry",
    "UsageRecord",
    "analytical_result",
    "agent_dependency",
    "agent_view_output",
    "chat_dependency",
    "read_report_snapshot",
    "register",
]
