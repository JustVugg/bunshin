/* The guest agent binary, embedded so the engine is a single file. */
	.section .rodata
	.global agent_start, agent_end
agent_start:
	.incbin AGENT_PATH
agent_end:
	.section .note.GNU-stack,"",@progbits
