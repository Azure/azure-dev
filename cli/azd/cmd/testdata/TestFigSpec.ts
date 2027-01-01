import { filepaths } from '../helpers/filepaths';

interface AzdEnvListItem {
	Name: string;
	DotEnvPath: string;
	HasLocal: boolean;
	HasRemote: boolean;
	IsDefault: boolean;
}

interface AzdTemplateListItem {
	name: string;
	description: string;
	repositoryPath: string;
	tags: string[];
}

interface AzdExtensionListItem {
	id: string;
	name: string;
	namespace: string;
	version: string;
	installedVersion: string;
	source: string;
}

interface AzdConfigOption {
	Key: string;
	Description: string;
	Type: string;
	AllowedValues?: string[] | null;
	Example?: string;
	EnvVar?: string;
}

function getEnvironmentVariableSuggestions(out: string): Fig.Suggestion[] {
	try {
		const envVars: Record<string, string> = JSON.parse(out);
		return Object.keys(envVars).map((key) => ({
			name: key,
		}));
	} catch {
		return [];
	}
}

const azdGenerators: Record<string, Fig.Generator> = {
	listEnvironments: {
		script: ['azd', 'env', 'list', '--output', 'json'],
		postProcess: (out) => {
			try {
				const envs: AzdEnvListItem[] = JSON.parse(out);
				return envs.map((env) => ({
					name: env.Name,
					displayName: env.IsDefault ? 'Default' : undefined,
				}));
			} catch {
				return [];
			}
		},
	},
	listEnvironmentVariables: {
		script: ['azd', 'env', 'get-values', '--output', 'json'],
		postProcess: getEnvironmentVariableSuggestions,
	},
	listEnvironmentVariablesForUnset: {
		script: ['azd', 'env', 'get-values', '--output', 'json'],
		postProcess: (out) => getEnvironmentVariableSuggestions(out)
			.filter((suggestion) => suggestion.name !== 'AZURE_ENV_NAME'),
	},
	listTemplates: {
		script: ['azd', 'template', 'list', '--output', 'json'],
		postProcess: (out) => {
			try {
				const templates: AzdTemplateListItem[] = JSON.parse(out);
				return templates.map((template) => ({
					name: template.repositoryPath,
					description: template.name,
				}));
			} catch {
				return [];
			}
		},
		cache: {
			strategy: 'stale-while-revalidate',
		}
	},
	listTemplateTags: {
		script: ['azd', 'template', 'list', '--output', 'json'],
		postProcess: (out) => {
			try {
				const templates: AzdTemplateListItem[] = JSON.parse(out);
				const tagsSet = new Set<string>();

				// Collect all unique tags from all templates
				templates.forEach((template) => {
					if (template.tags && Array.isArray(template.tags)) {
						template.tags.forEach((tag) => tagsSet.add(tag));
					}
				});

				// Convert set to array and return as suggestions
				return Array.from(tagsSet).sort().map((tag) => ({
					name: tag,
				}));
			} catch {
				return [];
			}
		},
		cache: {
			strategy: 'stale-while-revalidate',
		}
	},
	listTemplatesFiltered: {
		custom: async (tokens, executeCommand, generatorContext) => {
			// Find if there's a -f or --filter flag in the tokens
			let filterValue: string | undefined;
			for (let i = 0; i < tokens.length; i++) {
				if ((tokens[i] === '-f' || tokens[i] === '--filter') && i + 1 < tokens.length) {
					filterValue = tokens[i + 1];
					break;
				}
			}

			// Build the azd command with filter if present
			const args = ['template', 'list', '--output', 'json'];
			if (filterValue) {
				args.push('--filter', filterValue);
			}

			try {
				const { stdout } = await executeCommand({
					command: 'azd',
					args: args,
				});

				const templates: AzdTemplateListItem[] = JSON.parse(stdout);
				return templates.map((template) => ({
					name: template.repositoryPath,
					description: template.name,
				}));
			} catch {
				return [];
			}
		},
		cache: {
			strategy: 'stale-while-revalidate',
		}
	},
	listExtensions: {
		script: ['azd', 'ext', 'list', '--output', 'json'],
		postProcess: (out) => {
			try {
				const extensions: AzdExtensionListItem[] = JSON.parse(out);
				const uniqueExtensions = new Map<string, AzdExtensionListItem>();

				extensions.forEach((ext) => {
					if (!uniqueExtensions.has(ext.id)) {
						uniqueExtensions.set(ext.id, ext);
					}
				});

				return Array.from(uniqueExtensions.values()).map((ext) => ({
					name: ext.id,
					description: ext.name,
				}));
			} catch {
				return [];
			}
		},
		cache: {
			strategy: 'stale-while-revalidate',
		}
	},
	listInstalledExtensions: {
		script: ['azd', 'ext', 'list', '--installed', '--output', 'json'],
		postProcess: (out) => {
			try {
				const extensions: AzdExtensionListItem[] = JSON.parse(out);
				const uniqueExtensions = new Map<string, AzdExtensionListItem>();

				extensions.forEach((ext) => {
					if (!uniqueExtensions.has(ext.id)) {
						uniqueExtensions.set(ext.id, ext);
					}
				});

				return Array.from(uniqueExtensions.values()).map((ext) => ({
					name: ext.id,
					description: ext.name,
				}));
			} catch {
				return [];
			}
		},
	},
	listConfigKeys: {
		script: ['azd', 'config', 'options', '--output', 'json'],
		postProcess: (out) => {
			try {
				const options: AzdConfigOption[] = JSON.parse(out);
				return options
					.filter((opt) => opt.Type !== 'envvar') // Exclude environment-only options
					.map((opt) => ({
						name: opt.Key,
						description: opt.Description,
					}));
			} catch {
				return [];
			}
		},
		cache: {
			strategy: 'stale-while-revalidate',
		}
	},
};

const completionSpec: Fig.Spec = {
	name: 'azd',
	description: 'Azure Developer CLI',
	subcommands: [
		{
			name: ['add'],
			description: 'Add a component to your project.',
		},
		{
			name: ['ai'],
			description: 'Commands for the ai extension namespace.',
			subcommands: [
				{
					name: ['agent'],
					description: 'Ship prompt, hosted, and voice agents with Microsoft Foundry from your terminal.',
					subcommands: [
						{
							name: ['add'],
							description: 'Add a file-backed Agent service to the current azd project.',
							options: [
								{
									name: ['--file'],
									description: 'Path to a direct Agent definition file.',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['default', 'json'],
										},
									],
								},
								{
									name: ['--project'],
									description: 'Service key for the sole azure.ai.project service.',
									args: [
										{
											name: 'project',
										},
									],
								},
								{
									name: ['--source'],
									description: 'Override the Agent service\'s project directory.',
									args: [
										{
											name: 'source',
										},
									],
								},
							],
						},
						{
							name: ['code'],
							description: 'Manage agent source code.',
							subcommands: [
								{
									name: ['download'],
									description: 'Download agent source code from Foundry.',
									options: [
										{
											name: ['--dest', '-d'],
											description: 'Destination path (default: ./<agent-name>/ or ./<agent-name>.zip)',
											args: [
												{
													name: 'dest',
												},
											],
										},
										{
											name: ['--version', '-v'],
											description: 'Agent version to download (default: latest)',
											args: [
												{
													name: 'version',
												},
											],
										},
										{
											name: ['--zip'],
											description: 'Save as zip file instead of extracting',
										},
									],
								},
							],
						},
						{
							name: ['connection'],
							description: 'Manage connection service dependencies for an agent.',
							subcommands: [
								{
									name: ['add'],
									description: 'Add a connection service dependency to an agent service.',
									options: [
										{
											name: ['--agent'],
											description: 'Agent service name in azure.yaml.',
											args: [
												{
													name: 'agent',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a prompt, hosted, or voice agent.',
							options: [
								{
									name: ['--force'],
									description: 'Force deletion even if the agent has active sessions; required as consent in no-prompt mode',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'none'],
										},
									],
								},
								{
									name: ['--version'],
									description: 'Delete a specific version only (the agent itself remains)',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['doctor'],
							description: 'Diagnose problems with an azd ai agent project.',
							options: [
								{
									name: ['--local-only'],
									description: 'Skip remote (network-dependent) checks. Useful when offline, behind a proxy, or for a fast local triage.',
								},
								{
									name: ['--unredacted'],
									description: 'Show raw principal IDs, scope ARNs, and UPNs in the report.',
								},
							],
						},
						{
							name: ['endpoint'],
							description: 'Inspect agent endpoints and manage hosted endpoint/card configuration.',
							subcommands: [
								{
									name: ['show'],
									description: 'Show callable endpoints or hosted endpoint/card configuration.',
									options: [
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
									],
								},
								{
									name: ['update'],
									description: 'Update a hosted agent\'s endpoint and card without deploying a new version.',
									options: [
										{
											name: ['--force'],
											description: 'Skip confirmation prompts for breaking changes',
											isDangerous: true,
										},
									],
								},
							],
						},
						{
							name: ['eval'],
							description: 'Migration guidance for legacy agent evaluation',
							subcommands: [
								{
									name: ['generate'],
									description: 'Migration guidance for legacy agent evaluation',
								},
								{
									name: ['init'],
									description: 'Migration guidance for legacy agent evaluation',
								},
								{
									name: ['list'],
									description: 'Migration guidance for legacy agent evaluation',
								},
								{
									name: ['run'],
									description: 'Migration guidance for legacy agent evaluation',
								},
								{
									name: ['show'],
									description: 'Migration guidance for legacy agent evaluation',
								},
								{
									name: ['update'],
									description: 'Migration guidance for legacy agent evaluation',
								},
							],
						},
						{
							name: ['files'],
							description: 'Manage files in a hosted agent session.',
							subcommands: [
								{
									name: ['delete', 'remove', 'rm'],
									description: 'Delete a file or directory from a hosted agent session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--file', '-f'],
											description: 'Remote file or directory path to delete',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--recursive'],
											description: 'Recursively delete directories and their contents',
										},
										{
											name: ['--session-id', '-s'],
											description: 'Session ID override (defaults to last invoke session)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['download'],
									description: 'Download a file from a hosted agent session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--file', '-f'],
											description: 'Remote file path to download',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--session-id', '-s'],
											description: 'Session ID override (defaults to last invoke session)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--target-path', '-t'],
											description: 'Local destination path (defaults to remote filename)',
											args: [
												{
													name: 'target-path',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['list', 'ls'],
									description: 'List files in a hosted agent session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--session-id', '-s'],
											description: 'Session ID override (defaults to last invoke session)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['mkdir'],
									description: 'Create a directory in a hosted agent session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--dir', '-d'],
											description: 'Remote directory path to create',
											args: [
												{
													name: 'dir',
												},
											],
										},
										{
											name: ['--session-id', '-s'],
											description: 'Session ID override (defaults to last invoke session)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['stat'],
									description: 'Get file or directory metadata in a hosted agent session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--session-id', '-s'],
											description: 'Session ID override (defaults to last invoke session)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['upload'],
									description: 'Upload a file to a hosted agent session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--file', '-f'],
											description: 'Local file path to upload',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--session-id', '-s'],
											description: 'Session ID override (defaults to last invoke session)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--target-path', '-t'],
											description: 'Remote destination path (defaults to local filename)',
											args: [
												{
													name: 'target-path',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['init'],
							description: 'Initialize a new prompt, hosted, or voice agent project.',
							options: [
								{
									name: ['--acr-connection'],
									description: 'Foundry Azure Container Registry connection name to use for an existing project; incompatible with code deploy, --image, and prompt-voice agents',
									args: [
										{
											name: 'acr-connection',
										},
									],
								},
								{
									name: ['--acr-resource-id'],
									description: 'Existing ACR ARM resource ID for source builds in a new Foundry project (same subscription only)',
									args: [
										{
											name: 'acr-resource-id',
										},
									],
								},
								{
									name: ['--agent-name'],
									description: 'Foundry agent name to write to azure.yaml. Reusing a name creates a new version of the existing agent.',
									args: [
										{
											name: 'agent-name',
										},
									],
								},
								{
									name: ['--dep-resolution'],
									description: 'Dependency resolution for code deploy: \'remote_build\' or \'bundled\'. Defaults to \'remote_build\'.',
									args: [
										{
											name: 'dep-resolution',
										},
									],
								},
								{
									name: ['--deploy-mode'],
									description: 'Deployment mode: \'container\' (Docker image) or \'code\' (ZIP upload). Defaults to \'code\' for Python/.NET projects in --no-prompt.',
									args: [
										{
											name: 'deploy-mode',
										},
									],
								},
								{
									name: ['--description'],
									description: 'Prompt-agent description to write to azure.yaml. Used as the agent\'s human-readable summary.',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--entry-point'],
									description: 'Entry point file for code deploy (e.g., \'app.py\', \'MyAgent.dll\'). Required with --deploy-mode code --no-prompt.',
									args: [
										{
											name: 'entry-point',
										},
									],
								},
								{
									name: ['--force'],
									description: 'Allow existing agent service configurations to be overwritten. With --no-prompt, pre-consent when init requires overwrite confirmation.',
									isDangerous: true,
								},
								{
									name: ['--harness'],
									description: 'Optional execution harness for --kind prompt: \'microsoft_copilot_preview\' (Microsoft Copilot Brain+Hand).',
									args: [
										{
											name: 'harness',
										},
									],
								},
								{
									name: ['--image'],
									description: 'Pre-built container image URL (e.g., \'myacr.azurecr.io/agent:v1\'). Skips template/language selection, code scaffolding, Dockerfile-based source setup and build configuration, and ACR setup, and requires --agent-name. Incompatible with --deploy-mode code.',
									args: [
										{
											name: 'image',
										},
									],
								},
								{
									name: ['--infra'],
									description: 'Eject infrastructure-as-code from azure.yaml. Existing infrastructure is preserved and Foundry files are generated as a separate infra/foundry layer. A bare --infra ejects Bicep; --infra=terraform ejects Terraform and sets the Foundry layer provider to terraform; Bicep keeps the microsoft.foundry provider. --infra=bicep is explicit Bicep. When azure.yaml already declares a Foundry project service, runs as a standalone eject and skips the init prompts; otherwise init runs first and the eject follows it.',
									args: [
										{
											name: 'infra',
											isOptional: true,
										},
									],
								},
								{
									name: ['--instructions'],
									description: 'System instructions for a prompt agent, including one using --harness. Written to azure.yaml; not supported for hosted agents.',
									args: [
										{
											name: 'instructions',
										},
									],
								},
								{
									name: ['--kind'],
									description: 'Agent runtime to initialize: \'hosted\' (bring your own code/container), \'prompt\' (model + instructions; Foundry runs the agent), or \'prompt-voice\' (a declarative voice agent; use --model for the speech-to-speech model and --voice for the output voice agent). When omitted, the hosted runtime is used. With --no-prompt, \'prompt\' requires --agent-name and either --model or --model-deployment.',
									args: [
										{
											name: 'kind',
										},
									],
								},
								{
									name: ['--model'],
									description: 'For hosted and prompt agents, name of the AI model to deploy. Defaults to \'gpt-5.4-mini\' during interactive model selection; required to deploy a new model with --no-prompt. If --model-deployment is also provided, --model-deployment takes precedence except during template adoption, where the flags conflict. For new managed prompt voice agents, selects the service-hosted model (default: gpt-realtime); no model deployment is created.',
									args: [
										{
											name: 'model',
										},
									],
								},
								{
									name: ['--model-deployment', '-d'],
									description: 'Name of an existing model deployment to use from the Foundry project. Only used when paired with an existing Foundry project, either via --project-id or interactive prompts',
									args: [
										{
											name: 'model-deployment',
										},
									],
								},
								{
									name: ['--project-id', '-p'],
									description: 'Existing Microsoft Foundry Project Id to initialize your azd environment with',
									args: [
										{
											name: 'project-id',
										},
									],
								},
								{
									name: ['--protocol'],
									description: 'Protocols supported by the agent (responses, invocations, invocations_ws, activity, a2a). Can be specified multiple times.',
									isRepeatable: true,
									args: [
										{
											name: 'protocol',
										},
									],
								},
								{
									name: ['--rai-policy'],
									description: 'Responsible AI policy for a prompt or managed agent: \'none\' to inherit the account\'s default content filters, a policy name on the selected Foundry account, or a policy\'s full ARM resource ID. The policy must already exist; azd attaches it, it does not create it. When omitted, you are prompted to pick from the policies on the account; with --no-prompt no policy is attached. Ignored for hosted agents. Explicit --rai-policy is rejected when adopting an azure.yaml project document or a full repository template; declare policies in azure.yaml instead.',
									args: [
										{
											name: 'rai-policy',
										},
									],
								},
								{
									name: ['--registry-connection'],
									description: 'Name or ID of an existing Foundry project connection used to pull a private pre-built container image. Requires a pre-built image and is incompatible with code deploy.',
									args: [
										{
											name: 'registry-connection',
										},
									],
								},
								{
									name: ['--runtime'],
									description: 'Runtime for code deploy (e.g., \'python_3_13\', \'python_3_14\', \'dotnet_10\'). Required with --deploy-mode code --no-prompt.',
									args: [
										{
											name: 'runtime',
										},
									],
								},
								{
									name: ['--src', '-s'],
									description: 'Source directory for generated agents, or target directory when adopting an azure.yaml project',
									args: [
										{
											name: 'src',
										},
									],
								},
								{
									name: ['--template', '-t'],
									description: 'Path or supported GitHub URI to an azure.yaml project document',
									args: [
										{
											name: 'template',
										},
									],
								},
								{
									name: ['--voice'],
									description: 'Output voice for new prompt voice agents (--kind prompt-voice or the interactive voice option). Rejected for other init flows. For existing voice services, edit azure.yaml. Example: en-US-Ava:DragonHDLatestNeural.',
									args: [
										{
											name: 'voice',
										},
									],
								},
							],
						},
						{
							name: ['invocations'],
							description: 'Inspect and manage work created by invoking an agent.',
							subcommands: [
								{
									name: ['cancel'],
									description: 'Request cancellation of an invocation.',
									options: [
										{
											name: ['--agent-endpoint'],
											description: 'Full protocol endpoint URL of a deployed agent',
											args: [
												{
													name: 'agent-endpoint',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--id'],
											description: 'Service-assigned ID; defaults to the current ID for the agent and protocol',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['default'],
												},
											],
										},
										{
											name: ['--protocol', '-p'],
											description: 'Protocol to use: responses, invocations, or a2a (inferred from current invocation or saved deployment; operation support varies)',
											args: [
												{
													name: 'protocol',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['follow'],
									description: 'Replay and follow invocation output.',
									options: [
										{
											name: ['--agent-endpoint'],
											description: 'Full protocol endpoint URL of a deployed agent',
											args: [
												{
													name: 'agent-endpoint',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--id'],
											description: 'Service-assigned ID; defaults to the current ID for the agent and protocol',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['default'],
												},
											],
										},
										{
											name: ['--protocol', '-p'],
											description: 'Protocol to use: responses, invocations, or a2a (inferred from current invocation or saved deployment; operation support varies)',
											args: [
												{
													name: 'protocol',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show the service result for an invocation.',
									options: [
										{
											name: ['--agent-endpoint'],
											description: 'Full protocol endpoint URL of a deployed agent',
											args: [
												{
													name: 'agent-endpoint',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--id'],
											description: 'Service-assigned ID; defaults to the current ID for the agent and protocol',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--protocol', '-p'],
											description: 'Protocol to use: responses, invocations, or a2a (inferred from current invocation or saved deployment; operation support varies)',
											args: [
												{
													name: 'protocol',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['invoke'],
							description: 'Send a message to your prompt or hosted agent.',
							options: [
								{
									name: ['--a2a-version'],
									description: 'A2A wire version: 0.3 or 1.0. Defaults to 1.0 for messages; required with --input-file for a2a.',
									args: [
										{
											name: 'a2a-version',
										},
									],
								},
								{
									name: ['--agent-endpoint'],
									description: 'Full endpoint URL of a deployed agent (run \'azd ai agent show\' to see it). Invokes without requiring an azd project; protocol is derived from the URL.',
									args: [
										{
											name: 'agent-endpoint',
										},
									],
								},
								{
									name: ['--call-id'],
									description: 'Call ID header value (sent as x-agent-foundry-call-id for local responses/invocations only; ignored for remote requests)',
									args: [
										{
											name: 'call-id',
										},
									],
								},
								{
									name: ['--client-header'],
									description: 'Custom x-client-* request header in "Name: Value" format (repeatable). The responses and invocations protocols forward the x-client-* header family to the agent; other header names are rejected and the flag is not supported with a2a.',
									isRepeatable: true,
									args: [
										{
											name: 'client-header',
										},
									],
								},
								{
									name: ['--context-id'],
									description: 'A2A context ID returned by a previous invocation (plain messages only)',
									args: [
										{
											name: 'context-id',
										},
									],
								},
								{
									name: ['--conversation-id'],
									description: 'Explicit conversation ID override',
									args: [
										{
											name: 'conversation-id',
										},
									],
								},
								{
									name: ['--debug-latency'],
									description: 'Collect and show platform latency for remote responses/invocations; use --debug-latency=false to disable',
								},
								{
									name: ['--input-file', '-f'],
									description: 'Path to a file whose contents are sent as the request body',
									args: [
										{
											name: 'input-file',
										},
									],
								},
								{
									name: ['--local', '-l'],
									description: 'Invoke on localhost instead of Foundry',
								},
								{
									name: ['--long-running'],
									description: 'Continue service-side execution after disconnection; remain attached unless --no-wait is specified',
								},
								{
									name: ['--new-conversation'],
									description: 'Force a new conversation (discard saved one)',
								},
								{
									name: ['--new-session'],
									description: 'Force a new session (discard saved one)',
								},
								{
									name: ['--no-wait'],
									description: 'Return after receiving the service-assigned ID; requires --long-running',
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['default', 'raw'],
										},
									],
								},
								{
									name: ['--port'],
									description: 'Local server port',
									args: [
										{
											name: 'port',
										},
									],
								},
								{
									name: ['--protocol', '-p'],
									description: 'Protocol to use: responses, invocations, or a2a. Auto-detected from deployment data or the agent definition; pass --protocol when it cannot be determined.',
									args: [
										{
											name: 'protocol',
										},
									],
								},
								{
									name: ['--session-id', '-s'],
									description: 'Explicit session ID override',
									args: [
										{
											name: 'session-id',
										},
									],
								},
								{
									name: ['--timeout', '-t'],
									description: 'Request timeout in seconds (0 for no timeout)',
									args: [
										{
											name: 'timeout',
										},
									],
								},
								{
									name: ['--user-identity'],
									description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests); not supported with local a2a',
									args: [
										{
											name: 'user-identity',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Agent version to invoke (creates or reuses a session backed by that version)',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['monitor'],
							description: 'Monitor logs from a hosted agent.',
							options: [
								{
									name: ['--follow', '-f'],
									description: 'Stream logs in real-time',
								},
								{
									name: ['--raw'],
									description: 'Print the raw SSE stream without formatting',
								},
								{
									name: ['--session-id', '-s'],
									description: 'Session ID to stream logs for',
									args: [
										{
											name: 'session-id',
										},
									],
								},
								{
									name: ['--tail', '-l'],
									description: 'Number of trailing log lines to fetch (1-300)',
									args: [
										{
											name: 'tail',
										},
									],
								},
								{
									name: ['--type', '-t'],
									description: 'Type of logs: \'console\' (stdout/stderr) or \'system\' (container events)',
									args: [
										{
											name: 'type',
										},
									],
								},
								{
									name: ['--user-identity'],
									description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
									args: [
										{
											name: 'user-identity',
										},
									],
								},
								{
									name: ['--utc'],
									description: 'Display timestamps in UTC instead of local time',
								},
							],
						},
						{
							name: ['optimize'],
							description: 'Optimize AI agents, prompts, and skills.',
							subcommands: [
								{
									name: ['apply'],
									description: 'Apply optimized candidate configuration locally to your azd project.',
									options: [
										{
											name: ['--agent'],
											description: 'Agent service name from azure.yaml (auto-detected if only one exists)',
											args: [
												{
													name: 'agent',
												},
											],
										},
										{
											name: ['--candidate'],
											description: 'Candidate ID from optimization results (required)',
											args: [
												{
													name: 'candidate',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Optimization service endpoint (for local dev)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['cancel'],
									description: 'Cancel a running optimization job.',
									options: [
										{
											name: ['--endpoint'],
											description: 'Optimization service endpoint (for local dev)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['deploy'],
									description: 'Deploy a winning optimization candidate as a new agent version via the API.',
									options: [
										{
											name: ['--agent'],
											description: 'Agent service name from azure.yaml, or Foundry agent name outside a project',
											args: [
												{
													name: 'agent',
												},
											],
										},
										{
											name: ['--candidate'],
											description: 'Candidate ID from optimization results (required)',
											args: [
												{
													name: 'candidate',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Optimization service endpoint (for local dev)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['download'],
									description: 'Download a published optimization candidate file.',
									options: [
										{
											name: ['--candidate'],
											description: 'Candidate ID (required)',
											args: [
												{
													name: 'candidate',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Optimization service endpoint (for local dev)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--file', '-f'],
											description: 'Declared candidate file path (required)',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--target-path', '-t'],
											description: 'Local destination path (defaults to remote filename)',
											args: [
												{
													name: 'target-path',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List recent optimization runs.',
									options: [
										{
											name: ['--endpoint'],
											description: 'Optimization service endpoint (for local dev)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--limit'],
											description: 'Maximum number of results',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--status'],
											description: 'Filter by status (queued/in_progress/succeeded/failed/cancelled/skipped)',
											args: [
												{
													name: 'status',
												},
											],
										},
									],
								},
								{
									name: ['status'],
									description: 'Check the status of an optimization job.',
									options: [
										{
											name: ['--candidate'],
											description: 'Inspect this candidate\'s full details instead of the job',
											args: [
												{
													name: 'candidate',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Optimization service endpoint (for local dev)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--poll-interval'],
											description: 'Polling interval in seconds',
											args: [
												{
													name: 'poll-interval',
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--watch'],
											description: 'Poll until job completes',
										},
									],
								},
							],
							options: [
								{
									name: ['--agent', '-a'],
									description: 'Agent service name from azure.yaml, or Foundry agent name outside a project',
									args: [
										{
											name: 'agent',
										},
									],
								},
								{
									name: ['--config', '-c'],
									description: 'Optimization request file (YAML or JSON)',
									args: [
										{
											name: 'config',
										},
									],
								},
								{
									name: ['--dataset', '-d'],
									description: 'Local JSONL file or registered dataset as name:version',
									args: [
										{
											name: 'dataset',
										},
									],
								},
								{
									name: ['--endpoint'],
									description: 'Optimization service endpoint (for local dev)',
									args: [
										{
											name: 'endpoint',
										},
									],
								},
								{
									name: ['--eval'],
									description: 'Evaluation name to reuse from the selected evaluation configuration',
									args: [
										{
											name: 'eval',
										},
									],
								},
								{
									name: ['--eval-config'],
									description: 'Evaluation configuration from \'azd ai eval init\'',
									args: [
										{
											name: 'eval-config',
										},
									],
								},
								{
									name: ['--eval-model', '-m'],
									description: 'Model for evaluation-driven agent optimization',
									args: [
										{
											name: 'eval-model',
										},
									],
								},
								{
									name: ['--evaluator'],
									description: 'Built-in or custom evaluator name (repeatable; required when not set in config)',
									isRepeatable: true,
									args: [
										{
											name: 'evaluator',
										},
									],
								},
								{
									name: ['--goal'],
									description: 'Optimization goal: improve_quality or reduce_cost (service default improve_quality)',
									args: [
										{
											name: 'goal',
										},
									],
								},
								{
									name: ['--max-candidates'],
									description: 'Maximum number of optimization candidates to generate (must be >= 1; service default when omitted)',
									args: [
										{
											name: 'max-candidates',
										},
									],
								},
								{
									name: ['--no-wait'],
									description: 'Submit job and return immediately without waiting for completion',
								},
								{
									name: ['--optimize-model'],
									description: 'Model for optimization reasoning (gpt-5 family recommended; required)',
									args: [
										{
											name: 'optimize-model',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--poll-interval'],
									description: 'Polling interval in seconds',
									args: [
										{
											name: 'poll-interval',
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--target-model'],
									description: 'Model deployment to search as a candidate serving model (repeatable or comma-separated)',
									isRepeatable: true,
									args: [
										{
											name: 'target-model',
										},
									],
								},
							],
						},
						{
							name: ['pack'],
							description: 'Build a ready-to-sideload Teams app package for an activity agent.',
							options: [
								{
									name: ['--app-version'],
									description: 'Version stamped into the Teams app manifest. If specified, it overrides activity.publish.appVersion in azure.yaml; otherwise azd uses the azure.yaml value, and falls back to 1.0.0.',
									args: [
										{
											name: 'app-version',
										},
									],
								},
								{
									name: ['--display-name'],
									description: 'Display name for the Teams app. If specified, it overrides activity.publish.agentDisplayName in azure.yaml; otherwise azd uses the azure.yaml value, and falls back to the agent name.',
									args: [
										{
											name: 'display-name',
										},
									],
								},
								{
									name: ['--output-dir'],
									description: 'Directory to write appPackage.zip to (defaults to the agent source directory)',
									args: [
										{
											name: 'output-dir',
										},
									],
								},
								{
									name: ['--scope'],
									description: 'Publish scope for the package (personal: per-user sideload (no admin approval required); shared: shareable link distribution (no tenant-admin approval required); tenant: organization-wide catalog (requires IT-admin approval))',
									args: [
										{
											name: 'scope',
										},
									],
								},
							],
						},
						{
							name: ['publish'],
							description: 'Publish an activity agent as a Teams app to the Microsoft 365 store.',
							options: [
								{
									name: ['--access-boundary'],
									description: 'Digital Worker access boundary. Repeat to select multiple developer boundaries.',
									isRepeatable: true,
									args: [
										{
											name: 'access-boundary',
										},
									],
								},
								{
									name: ['--app-version'],
									description: 'Version stamped into the Teams app manifest. If specified, it overrides activity.publish.appVersion in azure.yaml; otherwise azd uses the azure.yaml value, and falls back to 1.0.0.',
									args: [
										{
											name: 'app-version',
										},
									],
								},
								{
									name: ['--clear-access-boundaries'],
									description: 'Clear all existing Digital Worker access boundaries.',
								},
								{
									name: ['--display-name'],
									description: 'Display name for the Teams app. If specified, it overrides activity.publish.agentDisplayName in azure.yaml; otherwise azd uses the azure.yaml value, and falls back to the agent name.',
									args: [
										{
											name: 'display-name',
										},
									],
								},
								{
									name: ['--optional-permission-scope'],
									description: 'Digital Worker permission in <resource-app-id>=<scope> form. Repeat to select multiple scopes.',
									isRepeatable: true,
									args: [
										{
											name: 'optional-permission-scope',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'none'],
										},
									],
								},
								{
									name: ['--scope'],
									description: 'Microsoft 365 publish scope (shared: shareable link distribution (no tenant-admin approval required); tenant: organization-wide catalog (requires IT-admin approval; alias: org); Digital Workers require tenant)',
									args: [
										{
											name: 'scope',
										},
									],
								},
							],
						},
						{
							name: ['run'],
							description: 'Run your agent locally for development.',
							options: [
								{
									name: ['--channel'],
									description: 'Channel for the Microsoft 365 Agents Playground (activity-protocol agents only)',
									args: [
										{
											name: 'channel',
										},
									],
								},
								{
									name: ['--inspector-port'],
									description: 'Port the Agent Inspector UI listens on (default: 8087)',
									args: [
										{
											name: 'inspector-port',
										},
									],
								},
								{
									name: ['--no-client'],
									description: 'Do not open the local client (Agent Inspector or Playground)',
								},
								{
									name: ['--port', '-p'],
									description: 'Port to listen on',
									args: [
										{
											name: 'port',
										},
									],
								},
								{
									name: ['--start-command', '-c'],
									description: 'Explicit startup command (overrides azure.yaml and auto-detection)',
									args: [
										{
											name: 'start-command',
										},
									],
								},
							],
						},
						{
							name: ['sample'],
							description: 'Browse the curated catalog of agent samples and azd templates.',
							subcommands: [
								{
									name: ['list', 'ls'],
									description: 'List available agent samples that can be used with `azd ai agent init -t`.',
									options: [
										{
											name: ['--featured-only'],
											description: 'Only include samples tagged \'featured\' (the curated starter list).',
										},
										{
											name: ['--language'],
											description: 'Filter by language token. Supported values: python, dotnetCsharp.',
											args: [
												{
													name: 'language',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'text'],
												},
											],
										},
										{
											name: ['--type'],
											description: 'Filter by template type. Supported values: azure.yaml, azd.',
											args: [
												{
													name: 'type',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['sessions'],
							description: 'Manage sessions for a hosted agent endpoint.',
							subcommands: [
								{
									name: ['create'],
									description: 'Create a new session for a hosted agent.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--session-id'],
											description: 'Optional caller-provided session ID (auto-generated if omitted)',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Agent version to back the session (auto-resolved from azd environment if omitted)',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete a session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List sessions for a hosted agent.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--limit'],
											description: 'Maximum number of sessions to return',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--pagination-token'],
											description: 'Continuation token from a previous list response',
											args: [
												{
													name: 'pagination-token',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show details of a session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
								{
									name: ['stop'],
									description: 'Stop a running session.',
									options: [
										{
											name: ['--agent-name', '-n'],
											description: 'Agent name (matches azure.yaml service name; auto-detected when only one exists)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--user-identity'],
											description: 'User identity header value (sent as x-agent-user-id for local invocations and x-ms-user-identity for remote requests)',
											args: [
												{
													name: 'user-identity',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show the status of a prompt, hosted, or voice agent.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
							],
						},
						{
							name: ['state-stores'],
							description: 'Inspect hosted-agent State Stores and manage their items.',
							subcommands: [
								{
									name: ['items'],
									description: 'Read, replace, and delete items in an existing State Store.',
									subcommands: [
										{
											name: ['delete'],
											description: 'Delete an item from an existing store.',
											options: [
												{
													name: ['--agent-endpoint'],
													description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
													args: [
														{
															name: 'agent-endpoint',
														},
													],
												},
												{
													name: ['--agent-name', '-n'],
													description: 'Agent service name in azure.yaml',
													args: [
														{
															name: 'agent-name',
														},
													],
												},
												{
													name: ['--if-match'],
													description: 'Only write if the current ETag matches (preserve its quotes)',
													args: [
														{
															name: 'if-match',
														},
													],
												},
												{
													name: ['--output', '-o'],
													description: 'The output format',
													args: [
														{
															name: 'output',
															suggestions: ['json', 'table'],
														},
													],
												},
												{
													name: ['--store'],
													description: 'Store name (defaults to the active store; does not change selection)',
													args: [
														{
															name: 'store',
														},
													],
												},
												{
													name: ['--yes', '-y'],
													description: 'Skip delete confirmation (required with --no-prompt)',
												},
											],
										},
										{
											name: ['list'],
											description: 'List one page of item keys and metadata, without values.',
											options: [
												{
													name: ['--after'],
													description: 'Continue after last_id from the previous JSON response',
													args: [
														{
															name: 'after',
														},
													],
												},
												{
													name: ['--agent-endpoint'],
													description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
													args: [
														{
															name: 'agent-endpoint',
														},
													],
												},
												{
													name: ['--agent-name', '-n'],
													description: 'Agent service name in azure.yaml',
													args: [
														{
															name: 'agent-name',
														},
													],
												},
												{
													name: ['--limit'],
													description: 'Maximum results per page (1-100)',
													args: [
														{
															name: 'limit',
														},
													],
												},
												{
													name: ['--order'],
													description: 'Service-defined order: asc or desc',
													args: [
														{
															name: 'order',
														},
													],
												},
												{
													name: ['--output', '-o'],
													description: 'The output format',
													args: [
														{
															name: 'output',
															suggestions: ['json', 'table'],
														},
													],
												},
												{
													name: ['--store'],
													description: 'Store name (defaults to the active store; does not change selection)',
													args: [
														{
															name: 'store',
														},
													],
												},
											],
										},
										{
											name: ['set'],
											description: 'Create or replace a JSON object item in an existing store.',
											options: [
												{
													name: ['--agent-endpoint'],
													description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
													args: [
														{
															name: 'agent-endpoint',
														},
													],
												},
												{
													name: ['--agent-name', '-n'],
													description: 'Agent service name in azure.yaml',
													args: [
														{
															name: 'agent-name',
														},
													],
												},
												{
													name: ['--if-match'],
													description: 'Only write if the current ETag matches (preserve its quotes)',
													args: [
														{
															name: 'if-match',
														},
													],
												},
												{
													name: ['--output', '-o'],
													description: 'The output format',
													args: [
														{
															name: 'output',
															suggestions: ['json', 'table'],
														},
													],
												},
												{
													name: ['--store'],
													description: 'Store name (defaults to the active store; does not change selection)',
													args: [
														{
															name: 'store',
														},
													],
												},
												{
													name: ['--tag'],
													description: 'Replacement key=value tag (up to 16; keys <=64, values <=256 characters; omission clears tags)',
													isRepeatable: true,
													args: [
														{
															name: 'tag',
														},
													],
												},
												{
													name: ['--value'],
													description: 'JSON object value (not a REST request envelope)',
													args: [
														{
															name: 'value',
														},
													],
												},
												{
													name: ['--value-file'],
													description: 'Read the JSON object from a file; - reads stdin',
													args: [
														{
															name: 'value-file',
														},
													],
												},
											],
										},
										{
											name: ['show'],
											description: 'Show an item\'s JSON value, tags, and ETag.',
											options: [
												{
													name: ['--agent-endpoint'],
													description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
													args: [
														{
															name: 'agent-endpoint',
														},
													],
												},
												{
													name: ['--agent-name', '-n'],
													description: 'Agent service name in azure.yaml',
													args: [
														{
															name: 'agent-name',
														},
													],
												},
												{
													name: ['--output', '-o'],
													description: 'The output format',
													args: [
														{
															name: 'output',
															suggestions: ['json', 'table'],
														},
													],
												},
												{
													name: ['--store'],
													description: 'Store name (defaults to the active store; does not change selection)',
													args: [
														{
															name: 'store',
														},
													],
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List one page of existing State Stores.',
									options: [
										{
											name: ['--after'],
											description: 'Continue after last_id from the previous JSON response',
											args: [
												{
													name: 'after',
												},
											],
										},
										{
											name: ['--agent-endpoint'],
											description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
											args: [
												{
													name: 'agent-endpoint',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Agent service name in azure.yaml',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--limit'],
											description: 'Maximum results per page (1-100)',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--order'],
											description: 'Service-defined order: asc or desc',
											args: [
												{
													name: 'order',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
									],
								},
								{
									name: ['select'],
									description: 'Validate and save the active store, or choose one interactively.',
									options: [
										{
											name: ['--agent-endpoint'],
											description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
											args: [
												{
													name: 'agent-endpoint',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Agent service name in azure.yaml',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show the named store or the active store.',
									options: [
										{
											name: ['--agent-endpoint'],
											description: 'HTTPS protocol endpoint URL of a deployed agent (not wss; cannot combine with --environment)',
											args: [
												{
													name: 'agent-endpoint',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Agent service name in azure.yaml',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['tasks'],
							description: 'Inspect hosted-agent Tasks.',
							subcommands: [
								{
									name: ['list'],
									description: 'List one page of Tasks for a hosted agent.',
									options: [
										{
											name: ['--after'],
											description: 'Opaque last_id from the previous JSON response',
											args: [
												{
													name: 'after',
												},
											],
										},
										{
											name: ['--agent-name', '-n'],
											description: 'Deployed agent name or local service name (resolved or selected when omitted)',
											args: [
												{
													name: 'agent-name',
												},
											],
										},
										{
											name: ['--has-error'],
											description: 'Filter by error presence (true or false)',
										},
										{
											name: ['--lease-expired'],
											description: 'Filter by expired lease (true or false)',
										},
										{
											name: ['--lease-owner'],
											description: 'Filter by lease owner',
											args: [
												{
													name: 'lease-owner',
												},
											],
										},
										{
											name: ['--limit'],
											description: 'Maximum results per page (1-100)',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--omit-attachment-values'],
											description: 'Omit attachment values in JSON output',
										},
										{
											name: ['--order'],
											description: 'Service-defined order: asc or desc',
											args: [
												{
													name: 'order',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--session-id'],
											description: 'Filter by exact session ID',
											args: [
												{
													name: 'session-id',
												},
											],
										},
										{
											name: ['--source-type'],
											description: 'Filter by source type',
											args: [
												{
													name: 'source-type',
												},
											],
										},
										{
											name: ['--status'],
											description: 'Filter: pending, in_progress, suspended, or completed',
											args: [
												{
													name: 'status',
												},
											],
										},
										{
											name: ['--tag'],
											description: 'Repeatable key:value tag equality (split at first colon)',
											isRepeatable: true,
											args: [
												{
													name: 'tag',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show a Task by its exact ID.',
									options: [
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['toolbox'],
							description: 'Manage toolbox service dependencies for an agent.',
							subcommands: [
								{
									name: ['add'],
									description: 'Add a toolbox service dependency to an agent service.',
									options: [
										{
											name: ['--agent'],
											description: 'Agent service name in azure.yaml.',
											args: [
												{
													name: 'agent',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Prints the version of the application',
						},
					],
				},
				{
					name: ['connection'],
					description: 'Manage Microsoft Foundry Connections from your terminal.',
					subcommands: [
						{
							name: ['add'],
							description: 'Add a local Connection service to this azd project.',
							options: [
								{
									name: ['--file'],
									description: 'Path to a Connection YAML or JSON definition',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project'],
									description: 'Existing azure.ai.project service key to own this Connection',
									args: [
										{
											name: 'project',
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['context'],
							description: 'Get the context of the azd project & environment.',
							options: [
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['create'],
							description: 'Create a new Foundry project connection.',
							options: [
								{
									name: ['--audience'],
									description: 'Token audience for user-entra-token/agentic-identity/project-managed-identity auth',
									args: [
										{
											name: 'audience',
										},
									],
								},
								{
									name: ['--auth-type'],
									description: 'Auth type: api-key, custom-keys, none, oauth2, user-entra-token, project-managed-identity, agentic-identity',
									args: [
										{
											name: 'auth-type',
										},
									],
								},
								{
									name: ['--authorization-url'],
									description: 'OAuth2 authorization endpoint URL',
									args: [
										{
											name: 'authorization-url',
										},
									],
								},
								{
									name: ['--client-id'],
									description: 'OAuth2 client ID (required for BYO OAuth2)',
									args: [
										{
											name: 'client-id',
										},
									],
								},
								{
									name: ['--client-secret'],
									description: 'OAuth2 client secret (required for BYO OAuth2)',
									args: [
										{
											name: 'client-secret',
										},
									],
								},
								{
									name: ['--connector-name'],
									description: 'Managed connector name (for OAuth2 connectors)',
									args: [
										{
											name: 'connector-name',
										},
									],
								},
								{
									name: ['--custom-key'],
									description: 'Custom key=value (repeatable, for custom-keys auth)',
									isRepeatable: true,
									args: [
										{
											name: 'custom-key',
										},
									],
								},
								{
									name: ['--force'],
									description: 'Replace existing connection (upsert)',
									isDangerous: true,
								},
								{
									name: ['--key'],
									description: 'API key (for api-key auth)',
									args: [
										{
											name: 'key',
										},
									],
								},
								{
									name: ['--kind'],
									description: 'Connection kind (e.g., remote-tool, remote-a2a, cognitive-search)',
									args: [
										{
											name: 'kind',
										},
									],
								},
								{
									name: ['--metadata'],
									description: 'Metadata key=value (repeatable; non-blank key required, empty value allowed)',
									isRepeatable: true,
									args: [
										{
											name: 'metadata',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--refresh-url'],
									description: 'OAuth2 token refresh URL',
									args: [
										{
											name: 'refresh-url',
										},
									],
								},
								{
									name: ['--scopes'],
									description: 'OAuth2 scopes (repeatable or comma-separated, e.g. --scopes read:user,user:email)',
									isRepeatable: true,
									args: [
										{
											name: 'scopes',
										},
									],
								},
								{
									name: ['--target'],
									description: 'Target URL or ARM resource ID',
									args: [
										{
											name: 'target',
										},
									],
								},
								{
									name: ['--token-url'],
									description: 'OAuth2 token endpoint URL',
									args: [
										{
											name: 'token-url',
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a connection.',
							options: [
								{
									name: ['--force'],
									description: 'Skip confirmation prompt',
									isDangerous: true,
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List connections in the Foundry project.',
							options: [
								{
									name: ['--kind'],
									description: 'Filter by connection kind (e.g., remote-tool)',
									args: [
										{
											name: 'kind',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show connection details.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--show-credentials'],
									description: 'Fetch credential values from the data plane',
								},
							],
						},
						{
							name: ['update'],
							description: 'Update a connection\'s target, credentials, or metadata.',
							options: [
								{
									name: ['--custom-key'],
									description: 'Update custom key=value (repeatable, for custom-keys auth)',
									isRepeatable: true,
									args: [
										{
											name: 'custom-key',
										},
									],
								},
								{
									name: ['--key'],
									description: 'New API key value (for api-key auth)',
									args: [
										{
											name: 'key',
										},
									],
								},
								{
									name: ['--metadata'],
									description: 'Set metadata key=value (repeatable, merged with existing metadata; non-blank key required, empty value allowed)',
									isRepeatable: true,
									args: [
										{
											name: 'metadata',
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--target'],
									description: 'New target URL or ARM resource ID',
									args: [
										{
											name: 'target',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote list, show, create, update, and delete only',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['cu'],
					description: 'Extension for Azure Content Understanding. (Preview)',
					subcommands: [
						{
							name: ['analyze'],
							description: 'Analyze local files, directories, or HTTPS URLs',
							options: [
								{
									name: ['--analyzer', '-a'],
									description: 'Analyzer ID (default: configured analyzer or prebuilt-layout)',
									args: [
										{
											name: 'analyzer',
										},
									],
								},
								{
									name: ['--api-version'],
									description: 'CU API version (default: resolved setting or 2025-11-01)',
									args: [
										{
											name: 'api-version',
										},
									],
								},
								{
									name: ['--concurrency', '-j'],
									description: 'Concurrent analyses (1-32)',
									args: [
										{
											name: 'concurrency',
										},
									],
								},
								{
									name: ['--dry-run'],
									description: 'Plan without analyzing, prompting, creating directories, or writing files',
								},
								{
									name: ['--endpoint'],
									description: 'Microsoft Foundry resource endpoint',
									args: [
										{
											name: 'endpoint',
										},
									],
								},
								{
									name: ['--file'],
									description: 'Local file (repeatable; cannot mix input modes)',
									isRepeatable: true,
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--inline', '-i'],
									description: 'Use preview inline analysis; never falls back to async',
								},
								{
									name: ['--on-existing'],
									description: 'Existing results: error, skip, reanalyze (default: CU_ON_EXISTS or error)',
									args: [
										{
											name: 'on-existing',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'Result format: default or markdown (YAML front matter and Markdown), json (complete response)',
									args: [
										{
											name: 'output',
											suggestions: ['default', 'markdown', 'json'],
										},
									],
								},
								{
									name: ['--output-dir', '-d'],
									description: 'Save source-relative result files in this directory',
									args: [
										{
											name: 'output-dir',
										},
									],
								},
								{
									name: ['--output-file'],
									description: 'Save one result to this file',
									args: [
										{
											name: 'output-file',
										},
									],
								},
								{
									name: ['--pattern'],
									description: 'Source-relative fnmatch pattern; requires --source',
									args: [
										{
											name: 'pattern',
										},
									],
								},
								{
									name: ['--pretty', '-p'],
									description: 'Pretty-print terminal output; false keeps original content; do not specify when saving results',
								},
								{
									name: ['--recursive', '-r'],
									description: 'Discover files recursively, excluding hidden directories',
								},
								{
									name: ['--report-file'],
									description: 'Save a new cu-cli/analyze-report/v1 report; never overwrite',
									args: [
										{
											name: 'report-file',
										},
									],
								},
								{
									name: ['--source'],
									description: 'Directory (repeatable; cannot mix input modes)',
									isRepeatable: true,
									args: [
										{
											name: 'source',
										},
									],
								},
								{
									name: ['--url'],
									description: 'HTTPS input URL (repeatable; cannot mix input modes)',
									isRepeatable: true,
									args: [
										{
											name: 'url',
										},
									],
								},
								{
									name: ['--usage'],
									description: 'Include usage in Markdown front matter, JSON output, summaries, and reports',
								},
								{
									name: ['--yes', '-y'],
									description: 'Confirm batches larger than 50 inputs without prompting',
								},
							],
						},
						{
							name: ['analyzer'],
							description: 'Manage Content Understanding analyzers',
							subcommands: [
								{
									name: ['copy'],
									description: 'Copy an analyzer without replacing an existing destination',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--destination'],
											description: 'Analyzer ID at the destination resource',
											args: [
												{
													name: 'destination',
												},
											],
										},
										{
											name: ['--destination-resource'],
											description: 'Account name, ARM account ID, or HTTPS endpoint',
											args: [
												{
													name: 'destination-resource',
												},
											],
										},
										{
											name: ['--destination-resource-group'],
											description: 'Resource group for account discovery',
											args: [
												{
													name: 'destination-resource-group',
												},
											],
										},
										{
											name: ['--destination-subscription'],
											description: 'Subscription for account discovery',
											args: [
												{
													name: 'destination-subscription',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Azure CU resource endpoint (services.ai.azure.com or cognitiveservices.azure.com; HTTPS port 443)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--source'],
											description: 'Analyzer ID at the source resource',
											args: [
												{
													name: 'source',
												},
											],
										},
										{
											name: ['--source-resource'],
											description: 'Account name, ARM account ID, or HTTPS endpoint',
											args: [
												{
													name: 'source-resource',
												},
											],
										},
										{
											name: ['--source-resource-group'],
											description: 'Resource group for account discovery',
											args: [
												{
													name: 'source-resource-group',
												},
											],
										},
										{
											name: ['--source-subscription'],
											description: 'Subscription for account discovery',
											args: [
												{
													name: 'source-subscription',
												},
											],
										},
									],
								},
								{
									name: ['create'],
									description: 'Create an analyzer from a JSON schema file',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Microsoft Foundry resource endpoint',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--name', '-n'],
											description: 'Custom analyzer ID: 1-64 ASCII letters, numbers, or underscores (-a is also accepted)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--schema', '-s'],
											description: 'Path to a JSON analyzer schema',
											args: [
												{
													name: 'schema',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete an analyzer',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Microsoft Foundry resource endpoint',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--name', '-n'],
											description: 'Analyzer name (-a is also accepted)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--yes', '-y'],
											description: 'Confirm deletion without prompting',
										},
									],
								},
								{
									name: ['list'],
									description: 'List analyzers in the Microsoft Foundry resource',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Microsoft Foundry resource endpoint',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--kind'],
											description: 'Filter by kind: all, prebuilt, custom',
											args: [
												{
													name: 'kind',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--sort-by'],
											description: 'Sort by analyzerId, createdAt, lastModifiedAt',
											args: [
												{
													name: 'sort-by',
												},
											],
										},
									],
								},
								{
									name: ['schema'],
									description: 'Author local analyzer schemas',
									subcommands: [
										{
											name: ['create'],
											description: 'Create a starter schema or derive fields from one document sample',
											options: [
												{
													name: ['--api-version'],
													description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
													args: [
														{
															name: 'api-version',
														},
													],
												},
												{
													name: ['--base'],
													description: 'Base analyzer name; defaults from --modality',
													args: [
														{
															name: 'base',
														},
													],
												},
												{
													name: ['--endpoint'],
													description: 'Azure CU resource endpoint (services.ai.azure.com or cognitiveservices.azure.com; HTTPS port 443)',
													args: [
														{
															name: 'endpoint',
														},
													],
												},
												{
													name: ['--force'],
													description: 'Explicitly replace an existing schema file; never replace the sample',
													isDangerous: true,
												},
												{
													name: ['--from-sample'],
													description: 'Suggest extraction fields from one local document',
													args: [
														{
															name: 'from-sample',
														},
													],
												},
												{
													name: ['--from-template'],
													description: 'Create an offline starter schema (the default)',
												},
												{
													name: ['--modality'],
													description: 'Modality: document, image, audio, or video',
													args: [
														{
															name: 'modality',
														},
													],
												},
												{
													name: ['--name', '-n'],
													description: 'Custom analyzer name (-a is also accepted)',
													args: [
														{
															name: 'name',
														},
													],
												},
												{
													name: ['--output', '-o'],
													description: 'Output format: default (complete JSON), json, or none',
													args: [
														{
															name: 'output',
															suggestions: ['default', 'json', 'none'],
														},
													],
												},
												{
													name: ['--output-file'],
													description: 'Save the schema as a local UTF-8 JSON file',
													args: [
														{
															name: 'output-file',
														},
													],
												},
												{
													name: ['--type'],
													description: 'Template style: extraction or classification',
													args: [
														{
															name: 'type',
														},
													],
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show a complete analyzer definition as JSON',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Microsoft Foundry resource endpoint',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--name', '-n'],
											description: 'Analyzer name (-a is also accepted)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
								{
									name: ['test'],
									description: 'Report field coverage and confidence over local samples',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--concurrency', '-j'],
											description: 'Concurrent sample analyses (1-16)',
											args: [
												{
													name: 'concurrency',
												},
											],
										},
										{
											name: ['--dry-run'],
											description: 'Show local samples without configuration, prompts, service calls, or writes',
										},
										{
											name: ['--endpoint'],
											description: 'Azure CU resource endpoint (services.ai.azure.com or cognitiveservices.azure.com; HTTPS port 443)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--file'],
											description: 'Local sample file (repeatable)',
											isRepeatable: true,
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--force'],
											description: 'Explicitly replace an existing test report; never replace sample inputs',
											isDangerous: true,
										},
										{
											name: ['--name', '-n'],
											description: 'Analyzer name (-a is also accepted)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--output-file'],
											description: 'Save the complete structured test report',
											args: [
												{
													name: 'output-file',
												},
											],
										},
										{
											name: ['--pattern'],
											description: 'Source-relative fnmatch pattern; requires --source',
											args: [
												{
													name: 'pattern',
												},
											],
										},
										{
											name: ['--recursive', '-r'],
											description: 'Discover samples recursively',
										},
										{
											name: ['--source'],
											description: 'Local sample directory (repeatable)',
											isRepeatable: true,
											args: [
												{
													name: 'source',
												},
											],
										},
										{
											name: ['--yes', '-y'],
											description: 'Confirm billed batches larger than 50 samples without prompting',
										},
									],
								},
								{
									name: ['validate'],
									description: 'Validate a local analyzer schema without host or service access',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--schema', '-s'],
											description: 'Path to a local UTF-8 JSON analyzer schema',
											args: [
												{
													name: 'schema',
												},
											],
										},
										{
											name: ['--spec'],
											description: 'Also validate against the bundled offline CU create contract',
										},
										{
											name: ['--strict'],
											description: 'Treat authoring warnings as validation failures',
										},
									],
								},
							],
						},
						{
							name: ['config'],
							description: 'Manage CU user defaults without an azd project',
							subcommands: [
								{
									name: ['get'],
									description: 'Show one stored CU user default',
									options: [
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List stored CU user defaults',
									options: [
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
								{
									name: ['set'],
									description: 'Validate and save one CU user default',
									options: [
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
								{
									name: ['unset'],
									description: 'Remove one CU user default',
									options: [
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['defaults'],
							description: 'Read or update CU resource model deployment defaults, not local azd configuration',
							subcommands: [
								{
									name: ['set'],
									description: 'Update Content Understanding service model deployment mappings',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Azure CU resource endpoint (services.ai.azure.com or cognitiveservices.azure.com; HTTPS port 443)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--from-environment'],
											description: 'Include resolved cu.modelDeployments; explicit --model mappings take precedence',
										},
										{
											name: ['--model'],
											description: 'Model mapping MODEL=DEPLOYMENT (repeatable)',
											isRepeatable: true,
											args: [
												{
													name: 'model',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--replace'],
											description: 'Skip the client-side merge with existing defaults; service merge-patch semantics still apply',
										},
									],
								},
								{
									name: ['show'],
									description: 'Show the complete Content Understanding service defaults',
									options: [
										{
											name: ['--api-version'],
											description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--endpoint'],
											description: 'Azure CU resource endpoint (services.ai.azure.com or cognitiveservices.azure.com; HTTPS port 443)',
											args: [
												{
													name: 'endpoint',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['doctor'],
							description: 'Check CU configuration, authentication, access, and generative readiness',
							options: [
								{
									name: ['--api-version'],
									description: 'CU API version: 2025-11-01 or YYYY-MM-DD-preview (default: resolved setting or GA)',
									args: [
										{
											name: 'api-version',
										},
									],
								},
								{
									name: ['--endpoint'],
									description: 'Azure CU resource endpoint (services.ai.azure.com or cognitiveservices.azure.com; HTTPS port 443)',
									args: [
										{
											name: 'endpoint',
										},
									],
								},
								{
									name: ['--fix-defaults'],
									description: 'Merge resolved cu.modelDeployments into service defaults and derive prebuilt aliases',
								},
								{
									name: ['--output', '-o'],
									description: 'Output format: default (human-readable), json, or none',
									args: [
										{
											name: 'output',
											suggestions: ['default', 'json', 'none'],
										},
									],
								},
							],
						},
						{
							name: ['env-var'],
							description: 'Discover supported environment variables and inspect set values',
							subcommands: [
								{
									name: ['list'],
									description: 'List currently set supported process variables with secrets redacted',
									options: [
										{
											name: ['--output', '-o'],
											description: 'Output format: default (complete JSON), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['infra'],
							description: 'Generate infrastructure and complete azd-managed provisioning',
							subcommands: [
								{
									name: ['generate'],
									description: 'Generate the canonical azd/Bicep project',
									options: [
										{
											name: ['--api-version'],
											description: 'Content Understanding API version (default: GA)',
											args: [
												{
													name: 'api-version',
												},
											],
										},
										{
											name: ['--assign-roles'],
											description: 'Assign Cognitive Services User to a new Foundry account (requires role-assignment permissions)',
										},
										{
											name: ['--force'],
											description: 'Replace known generated files and force CU configuration setup',
											isDangerous: true,
										},
										{
											name: ['--foundry-endpoint'],
											description: 'Existing Foundry account name, ARM ID, or endpoint',
											args: [
												{
													name: 'foundry-endpoint',
												},
											],
										},
										{
											name: ['--foundry-prefix'],
											description: 'Prefix for a new Foundry account',
											args: [
												{
													name: 'foundry-prefix',
												},
											],
										},
										{
											name: ['--location', '-l'],
											description: 'CU-supported Azure region (default: eastus2)',
											args: [
												{
													name: 'location',
												},
											],
										},
										{
											name: ['--models'],
											description: 'prompt, recommended, none, or comma-separated model@version selectors',
											args: [
												{
													name: 'models',
												},
											],
										},
										{
											name: ['--no-assign-roles'],
											description: 'Do not add data-plane role assignments (the default)',
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: default (human-readable), json, or none',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--output-dir', '-d'],
											description: 'Generated project directory',
											args: [
												{
													name: 'output-dir',
												},
											],
										},
										{
											name: ['--subscription'],
											description: 'Azure subscription name or ID (overrides azd defaults)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['dataset'],
					description: 'Register and version Foundry datasets from your terminal. (Beta)',
					subcommands: [
						{
							name: ['create'],
							description: 'Register a dataset, publishing its first version.',
							options: [
								{
									name: ['--from-file'],
									description: 'Path to a .jsonl file, or a directory containing one.',
									args: [
										{
											name: 'from-file',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Version to publish. Omit to publish the next version after the latest registered.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a dataset version.',
							options: [
								{
									name: ['--force'],
									description: 'Delete without asking for confirmation.',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Version to delete.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['download'],
							description: 'Download a registered dataset version\'s content.',
							options: [
								{
									name: ['--force'],
									description: 'Overwrite files that already exist.',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--output-dir'],
									description: 'Directory to write into. Defaults to the current directory.',
									args: [
										{
											name: 'output-dir',
										},
									],
								},
								{
									name: ['--output-file'],
									description: 'Exact path to write. Only valid for a single-file dataset.',
									args: [
										{
											name: 'output-file',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Version to download. Omit for the latest, which is reported.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['help'],
							description: 'Help about any command',
						},
						{
							name: ['list'],
							description: 'List the project\'s datasets.',
							options: [
								{
									name: ['--all'],
									description: 'Show every row.',
								},
								{
									name: ['--limit'],
									description: 'Rows to show. Defaults to 20.',
									args: [
										{
											name: 'limit',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tag'],
									description: 'Keep only datasets carrying this key=value tag. Repeatable, and repeats narrow rather than widen.',
									isRepeatable: true,
									args: [
										{
											name: 'tag',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show a dataset version.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Version to show. Omit for the latest.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['update'],
							description: 'Publish a new version of a dataset.',
							options: [
								{
									name: ['--from-file'],
									description: 'Path to a .jsonl file, or a directory containing one.',
									args: [
										{
											name: 'from-file',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Version to publish. Omit to publish the next version after the latest registered.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
							],
						},
						{
							name: ['versions'],
							description: 'Inspect the versions of one dataset.',
							subcommands: [
								{
									name: ['list'],
									description: 'List the versions of a dataset.',
									options: [
										{
											name: ['--all'],
											description: 'Show every row.',
										},
										{
											name: ['--limit'],
											description: 'Rows to show. Defaults to 20.',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['eval'],
					description: 'Define and run Foundry evaluations from your terminal. (Beta)',
					subcommands: [
						{
							name: ['create'],
							description: 'Create one eval declared in the configuration.',
							options: [
								{
									name: ['--from-file'],
									description: 'Read the configuration from this path instead of the eval directory.',
									args: [
										{
											name: 'from-file',
										},
									],
								},
								{
									name: ['--path'],
									description: 'Configuration file or directory to read from. New .yaml or .yml paths are files; existing directories remain directories. Defaults to the directory init scaffolded, otherwise ./evals.',
									args: [
										{
											name: 'path',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['dataset'],
							description: 'Manage evaluation datasets.',
							subcommands: [
								{
									name: ['create'],
									description: 'Register a dataset, publishing its first version.',
									options: [
										{
											name: ['--from-file'],
											description: 'Path to a .jsonl file, or a directory containing one.',
											args: [
												{
													name: 'from-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to publish as the dataset\'s first. Omit for 1.0.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete a dataset version.',
									options: [
										{
											name: ['--force'],
											description: 'Delete without asking for confirmation.',
											isDangerous: true,
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to delete.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['download'],
									description: 'Download a registered dataset version\'s content.',
									options: [
										{
											name: ['--force'],
											description: 'Overwrite files that already exist.',
											isDangerous: true,
										},
										{
											name: ['--output-dir'],
											description: 'Directory to write into. Defaults to the current directory.',
											args: [
												{
													name: 'output-dir',
												},
											],
										},
										{
											name: ['--output-file'],
											description: 'Exact path to write. Only valid for a single-file dataset.',
											args: [
												{
													name: 'output-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to download. Omit for the latest, which is reported.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List the project\'s datasets.',
									options: [
										{
											name: ['--all'],
											description: 'Show every row.',
										},
										{
											name: ['--limit'],
											description: 'Rows to show. Defaults to 20.',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--tag'],
											description: 'Keep only datasets carrying this key=value tag. Repeatable, and repeats narrow rather than widen.',
											isRepeatable: true,
											args: [
												{
													name: 'tag',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show a dataset version.',
									options: [
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to show. Omit for the latest.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['update'],
									description: 'Publish a new version of a dataset.',
									options: [
										{
											name: ['--from-file'],
											description: 'Path to a .jsonl file, or a directory containing one.',
											args: [
												{
													name: 'from-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to publish. Omit to publish the next version after the latest registered.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['versions'],
									description: 'Inspect the versions of one dataset.',
									subcommands: [
										{
											name: ['list'],
											description: 'List the versions of a dataset.',
											options: [
												{
													name: ['--all'],
													description: 'Show every row.',
												},
												{
													name: ['--limit'],
													description: 'Rows to show. Defaults to 20.',
													args: [
														{
															name: 'limit',
														},
													],
												},
												{
													name: ['--project-endpoint'],
													description: 'Foundry project endpoint.',
													args: [
														{
															name: 'project-endpoint',
														},
													],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete an eval and everything under it.',
							options: [
								{
									name: ['--force'],
									description: 'Delete without asking for confirmation.',
									isDangerous: true,
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['evaluator'],
							description: 'Manage custom evaluators.',
							subcommands: [
								{
									name: ['create'],
									description: 'Register an evaluator, publishing its first version.',
									options: [
										{
											name: ['--from-file'],
											description: 'Path to the evaluator JSON file.',
											args: [
												{
													name: 'from-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete an evaluator version.',
									options: [
										{
											name: ['--force'],
											description: 'Delete without asking for confirmation.',
											isDangerous: true,
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to delete.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['download'],
									description: 'Download an editable evaluator rubric.',
									options: [
										{
											name: ['--force'],
											description: 'Overwrite a file that already exists.',
											isDangerous: true,
										},
										{
											name: ['--output-dir'],
											description: 'Directory to write into. Defaults to the current directory.',
											args: [
												{
													name: 'output-dir',
												},
											],
										},
										{
											name: ['--output-file'],
											description: 'Exact path to write.',
											args: [
												{
													name: 'output-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to download. Omit for the latest, which is reported.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List the project\'s evaluators, or the built-in ones.',
									options: [
										{
											name: ['--all'],
											description: 'Show every row.',
										},
										{
											name: ['--builtin'],
											description: 'List the built-in evaluators instead of the project\'s own.',
										},
										{
											name: ['--limit'],
											description: 'Rows to show. Defaults to 20.',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show an evaluator definition.',
									options: [
										{
											name: ['--output-file'],
											description: 'Write the evaluator document to this path instead of stdout.',
											args: [
												{
													name: 'output-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Version to show. Omit for the latest.',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['update'],
									description: 'Publish a new version of an evaluator.',
									options: [
										{
											name: ['--from-file'],
											description: 'Path to the evaluator JSON file.',
											args: [
												{
													name: 'from-file',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['versions'],
									description: 'Inspect the versions of one evaluator.',
									subcommands: [
										{
											name: ['list'],
											description: 'List the versions of an evaluator.',
											options: [
												{
													name: ['--all'],
													description: 'Show every row.',
												},
												{
													name: ['--limit'],
													description: 'Rows to show. Defaults to 20.',
													args: [
														{
															name: 'limit',
														},
													],
												},
												{
													name: ['--project-endpoint'],
													description: 'Foundry project endpoint.',
													args: [
														{
															name: 'project-endpoint',
														},
													],
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['generate'],
							description: 'Generate a dataset and a rubric evaluator, and download them.',
							options: [
								{
									name: ['--agent-instruction'],
									description: 'What the agent does and what to test. Skips instruction detection and selection.',
									args: [
										{
											name: 'agent-instruction',
										},
									],
								},
								{
									name: ['--agent-instruction-file'],
									description: 'Read instructions from a local text file. Mutually exclusive with --agent-instruction; skips instruction detection and selection.',
									args: [
										{
											name: 'agent-instruction-file',
										},
									],
								},
								{
									name: ['--dataset'],
									description: 'Generate only the dataset. Omit both flags to generate both.',
								},
								{
									name: ['--dataset-name'],
									description: 'Name for the generated dataset (at most 50 characters). Defaults to <deployed-agent>-turn-tests or <deployed-agent>-conversation-tests. Long default prefixes are shortened consistently; explicit names are not.',
									args: [
										{
											name: 'dataset-name',
										},
									],
								},
								{
									name: ['--evaluation-level'],
									description: 'What one generated row is: turn or conversation. Defaults to turn. Dataset only.',
									args: [
										{
											name: 'evaluation-level',
										},
									],
								},
								{
									name: ['--evaluator'],
									description: 'Generate only the evaluator. Omit both flags to generate both.',
								},
								{
									name: ['--evaluator-name'],
									description: 'Name for the generated evaluator. Defaults to <deployed-agent>-evaluator.',
									args: [
										{
											name: 'evaluator-name',
										},
									],
								},
								{
									name: ['--force'],
									description: 'Overwrite an artifact file that already exists.',
									isDangerous: true,
								},
								{
									name: ['--from'],
									description: 'Where the dataset\'s rows come from: traces, agent, prompt. Repeatable, and the service accepts more than one. Defaults to traces when the project has Application Insights connected, otherwise agent. Dataset only.',
									isRepeatable: true,
									args: [
										{
											name: 'from',
										},
									],
								},
								{
									name: ['--generation-model'],
									description: 'Model deployment that generates the artifact.',
									args: [
										{
											name: 'generation-model',
										},
									],
								},
								{
									name: ['--max-samples'],
									description: 'Rows to synthesize (15-1000). Defaults to 15. Dataset only.',
									args: [
										{
											name: 'max-samples',
										},
									],
								},
								{
									name: ['--no-wait'],
									description: 'Submit the job and return its id without polling.',
								},
								{
									name: ['--output-dir'],
									description: 'Directory the generated artifact is written to.',
									args: [
										{
											name: 'output-dir',
										},
									],
								},
								{
									name: ['--path'],
									description: 'Directory holding the evaluation configuration. Defaults to the directory init scaffolded, otherwise ./evals.',
									args: [
										{
											name: 'path',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--target'],
									description: 'Agent whose context seeds generation.',
									args: [
										{
											name: 'target',
										},
									],
								},
								{
									name: ['--trace-days'],
									description: 'Days of traces to seed the evaluator\'s rubric. 0 disables.',
									args: [
										{
											name: 'trace-days',
										},
									],
								},
								{
									name: ['--wait'],
									description: 'Block until the job finishes.',
								},
							],
						},
						{
							name: ['help'],
							description: 'Help about any command',
						},
						{
							name: ['init'],
							description: 'Scaffold evaluation config for an agent or completed conversations.',
							options: [
								{
									name: ['--conversation-mode'],
									description: 'Conversation dataset mode: static scores completed messages without a target; simulation uses scenario seeds and an agent target. Prompts for conversation datasets; defaults to static without prompts.',
									args: [
										{
											name: 'conversation-mode',
										},
									],
								},
								{
									name: ['--dataset'],
									description: 'Path to a local .jsonl, or the name of a registered dataset.',
									args: [
										{
											name: 'dataset',
										},
									],
								},
								{
									name: ['--evaluation-level'],
									description: 'What one evaluated sample is: turn for a single request and response, conversation for the whole multi-turn interaction. Defaults to turn.',
									args: [
										{
											name: 'evaluation-level',
										},
									],
								},
								{
									name: ['--evaluator'],
									description: 'Evaluator reference, repeatable and comma-separated. Use builtin.<name> for a built-in, or a declared custom evaluator compatible with the selected level. Defaults to builtin.task_completion. Replaces the defaults; an explicitly empty selection is invalid.',
									isRepeatable: true,
									args: [
										{
											name: 'evaluator',
										},
									],
								},
								{
									name: ['--judge-model'],
									description: 'Model deployment the graders judge with. Detected locally when omitted; prompts if unavailable.',
									args: [
										{
											name: 'judge-model',
										},
									],
								},
								{
									name: ['--max-traces'],
									description: 'Cap on traces read by a --source traces eval. Delete maxTraces from the file to take the service default instead.',
									args: [
										{
											name: 'max-traces',
										},
									],
								},
								{
									name: ['--max-turns'],
									description: 'Maximum turns per simulated conversation (1-20). Omit for the service default.',
									args: [
										{
											name: 'max-turns',
										},
									],
								},
								{
									name: ['--name'],
									description: 'Name of the eval. Defaults to <agent>-<source-or-mode>-<level>-eval, using trace, dataset, static or simulation and turn or conversation. Static mode uses the sole local agent as a naming hint, or omits the prefix when ambiguous or absent. Numbered only when that descriptive name is taken.',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--num-conversations'],
									description: 'Conversations per seed in simulation mode (1-5).',
									args: [
										{
											name: 'num-conversations',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'Output format: default (human-readable) or json.',
									args: [
										{
											name: 'output',
										},
									],
								},
								{
									name: ['--path'],
									description: 'Configuration file or directory to write into. Used verbatim, never re-rooted. New .yaml or .yml paths are files; existing directories remain directories. Selected symbolic links are rejected; select the target directly. Defaults to the directory an earlier init scaffolded, otherwise ./evals.',
									args: [
										{
											name: 'path',
										},
									],
								},
								{
									name: ['--simulation-model'],
									description: 'Model name or connection-name/model-deployment for the simulated user. Plain names need no connection lookup; qualified references use eligible Azure OpenAI project connections. No whitespace or control characters. Independent of generation and judge models.',
									args: [
										{
											name: 'simulation-model',
										},
									],
								},
								{
									name: ['--source'],
									description: 'Where rows come from: dataset or traces. Defaults to traces when the azd environment records an Application Insights connection, otherwise dataset.',
									args: [
										{
											name: 'source',
										},
									],
								},
								{
									name: ['--target'],
									description: 'Agent to invoke for turn datasets or simulation, or filter for traces. Not allowed in static mode. Detected when the project has one agent; prompts when it has several.',
									args: [
										{
											name: 'target',
										},
									],
								},
								{
									name: ['--trace-days'],
									description: 'How far back a --source traces eval reads: 1, 7, or 30 days. Set lookbackHours in the file for any other window.',
									args: [
										{
											name: 'trace-days',
										},
									],
								},
							],
						},
						{
							name: ['job'],
							description: 'Inspect, cancel and delete generation jobs.',
							subcommands: [
								{
									name: ['cancel'],
									description: 'Cancel an in-flight generation job.',
									options: [
										{
											name: ['--dataset'],
											description: 'Required (or --evaluator). Act on dataset generation jobs.',
										},
										{
											name: ['--evaluator'],
											description: 'Required (or --dataset). Act on evaluator generation jobs.',
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete a generation job record.',
									options: [
										{
											name: ['--dataset'],
											description: 'Required (or --evaluator). Act on dataset generation jobs.',
										},
										{
											name: ['--evaluator'],
											description: 'Required (or --dataset). Act on evaluator generation jobs.',
										},
										{
											name: ['--force'],
											description: 'Delete without asking for confirmation.',
											isDangerous: true,
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List the project\'s generation jobs.',
									options: [
										{
											name: ['--after'],
											description: 'Resume after this id, which the previous page printed.',
											args: [
												{
													name: 'after',
												},
											],
										},
										{
											name: ['--all'],
											description: 'Retrieve every page. Overrides --limit.',
										},
										{
											name: ['--dataset'],
											description: 'Required (or --evaluator). Act on dataset generation jobs.',
										},
										{
											name: ['--evaluator'],
											description: 'Required (or --dataset). Act on evaluator generation jobs.',
										},
										{
											name: ['--limit'],
											description: 'Rows per page. Defaults to 20.',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show a generation job, and collect its artifact once it has finished.',
									options: [
										{
											name: ['--dataset'],
											description: 'Required (or --evaluator). Act on dataset generation jobs.',
										},
										{
											name: ['--evaluator'],
											description: 'Required (or --dataset). Act on evaluator generation jobs.',
										},
										{
											name: ['--force'],
											description: 'Replace a collected artifact and, for evaluators, refresh its catalog metadata.',
											isDangerous: true,
										},
										{
											name: ['--output-dir'],
											description: 'Directory the collected artifact is written to.',
											args: [
												{
													name: 'output-dir',
												},
											],
										},
										{
											name: ['--path'],
											description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
											args: [
												{
													name: 'path',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List the project\'s evals, a page at a time.',
							options: [
								{
									name: ['--after'],
									description: 'Resume after this id, which the previous page printed.',
									args: [
										{
											name: 'after',
										},
									],
								},
								{
									name: ['--all'],
									description: 'Retrieve every page. Overrides --limit.',
								},
								{
									name: ['--limit'],
									description: 'Rows per page. Defaults to 20.',
									args: [
										{
											name: 'limit',
										},
									],
								},
								{
									name: ['--name'],
									description: 'Only evals whose name contains this, compared without case. Searches every page.',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['run'],
							description: 'Start and inspect evaluation runs.',
							subcommands: [
								{
									name: ['cancel'],
									description: 'Cancel an in-flight run.',
									options: [
										{
											name: ['--eval'],
											description: 'Name of the eval declared in the configuration, or its id.',
											args: [
												{
													name: 'eval',
												},
											],
										},
										{
											name: ['--path'],
											description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
											args: [
												{
													name: 'path',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--run'],
											description: 'Run to act on. Defaults to the last run recorded for --eval.',
											args: [
												{
													name: 'run',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete a run.',
									options: [
										{
											name: ['--eval'],
											description: 'Name of the eval declared in the configuration, or its id.',
											args: [
												{
													name: 'eval',
												},
											],
										},
										{
											name: ['--force'],
											description: 'Delete without asking for confirmation.',
											isDangerous: true,
										},
										{
											name: ['--path'],
											description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
											args: [
												{
													name: 'path',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List runs for an eval.',
									options: [
										{
											name: ['--after'],
											description: 'Resume after this id, which the previous page printed.',
											args: [
												{
													name: 'after',
												},
											],
										},
										{
											name: ['--all'],
											description: 'Retrieve every page. Overrides --limit.',
										},
										{
											name: ['--eval'],
											description: 'Name of the eval declared in the configuration, or its id.',
											args: [
												{
													name: 'eval',
												},
											],
										},
										{
											name: ['--limit'],
											description: 'Rows per page. Defaults to 20.',
											args: [
												{
													name: 'limit',
												},
											],
										},
										{
											name: ['--path'],
											description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
											args: [
												{
													name: 'path',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['output'],
									description: 'Inspect the per-sample results of a run.',
									subcommands: [
										{
											name: ['export'],
											description: 'Export the complete run results as JSON.',
											options: [
												{
													name: ['--eval'],
													description: 'Name of the eval declared in the configuration, or its id.',
													args: [
														{
															name: 'eval',
														},
													],
												},
												{
													name: ['--force'],
													description: 'Replace an output file that already exists.',
													isDangerous: true,
												},
												{
													name: ['--format'],
													description: 'Output format. Only json is supported.',
													args: [
														{
															name: 'format',
														},
													],
												},
												{
													name: ['--output-file'],
													description: 'Write the document to this path. Required; pass - to write to stdout.',
													args: [
														{
															name: 'output-file',
														},
													],
												},
												{
													name: ['--path'],
													description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
													args: [
														{
															name: 'path',
														},
													],
												},
												{
													name: ['--project-endpoint'],
													description: 'Foundry project endpoint.',
													args: [
														{
															name: 'project-endpoint',
														},
													],
												},
												{
													name: ['--run'],
													description: 'Run to act on. Defaults to the last run recorded for --eval.',
													args: [
														{
															name: 'run',
														},
													],
												},
											],
										},
										{
											name: ['list'],
											description: 'List the per-sample results of a run.',
											options: [
												{
													name: ['--after'],
													description: 'Resume after this id, which the previous page printed.',
													args: [
														{
															name: 'after',
														},
													],
												},
												{
													name: ['--all'],
													description: 'Retrieve every page. Overrides --limit.',
												},
												{
													name: ['--eval'],
													description: 'Name of the eval declared in the configuration, or its id.',
													args: [
														{
															name: 'eval',
														},
													],
												},
												{
													name: ['--failed-only'],
													description: 'Show only the items that failed. Shorthand for --status failed.',
												},
												{
													name: ['--limit'],
													description: 'Rows per page. Defaults to 10.',
													args: [
														{
															name: 'limit',
														},
													],
												},
												{
													name: ['--output-file'],
													description: 'Write JSON results to this path. Writes every row unless --limit narrows it.',
													args: [
														{
															name: 'output-file',
														},
													],
												},
												{
													name: ['--path'],
													description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
													args: [
														{
															name: 'path',
														},
													],
												},
												{
													name: ['--project-endpoint'],
													description: 'Foundry project endpoint.',
													args: [
														{
															name: 'project-endpoint',
														},
													],
												},
												{
													name: ['--run'],
													description: 'Run to act on. Defaults to the last run recorded for --eval.',
													args: [
														{
															name: 'run',
														},
													],
												},
												{
													name: ['--status'],
													description: 'Show only items with these outcomes: passed, failed, errored, skipped (comma-separated).',
													args: [
														{
															name: 'status',
														},
													],
												},
											],
										},
										{
											name: ['show'],
											description: 'Show a single evaluated row. The id is the ITEM column of `run output list`.',
											options: [
												{
													name: ['--eval'],
													description: 'Name of the eval declared in the configuration, or its id.',
													args: [
														{
															name: 'eval',
														},
													],
												},
												{
													name: ['--path'],
													description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
													args: [
														{
															name: 'path',
														},
													],
												},
												{
													name: ['--project-endpoint'],
													description: 'Foundry project endpoint.',
													args: [
														{
															name: 'project-endpoint',
														},
													],
												},
												{
													name: ['--run'],
													description: 'Run to act on. Defaults to the last run recorded for --eval.',
													args: [
														{
															name: 'run',
														},
													],
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show a single run.',
									options: [
										{
											name: ['--eval'],
											description: 'Name of the eval declared in the configuration, or its id.',
											args: [
												{
													name: 'eval',
												},
											],
										},
										{
											name: ['--fail-on'],
											description: 'Fail when the run misses this threshold: any-failure, or pass-rate=<0..1>. pass-rate is passed test cases divided by total test cases, so failed, errored, skipped, and otherwise unpassed rows count against the run. Exits 1.',
											args: [
												{
													name: 'fail-on',
												},
											],
										},
										{
											name: ['--path'],
											description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
											args: [
												{
													name: 'path',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--run'],
											description: 'Run to act on. Defaults to the last run recorded for --eval.',
											args: [
												{
													name: 'run',
												},
											],
										},
										{
											name: ['--wait'],
											description: 'Block until the run reaches a terminal state before reporting.',
										},
									],
								},
								{
									name: ['start'],
									description: 'Start a run of an eval that has been deployed.',
									options: [
										{
											name: ['--dataset'],
											description: 'Name of a dataset declared in the eval configuration, to read instead of the one the eval uses. It must satisfy the eval\'s column schema. Not supported with source.type: local.',
											args: [
												{
													name: 'dataset',
												},
											],
										},
										{
											name: ['--eval'],
											description: 'Name of the eval to run, or its id. Defaults to the only one declared.',
											args: [
												{
													name: 'eval',
												},
											],
										},
										{
											name: ['--fail-on'],
											description: 'Fail when the run misses this threshold: any-failure, or pass-rate=<0..1>. pass-rate is passed test cases divided by total test cases, so failed, errored, skipped, and otherwise unpassed rows count against the run. Exits 1.',
											args: [
												{
													name: 'fail-on',
												},
											],
										},
										{
											name: ['--max-samples'],
											description: 'Cap explicit local-source or unregistered dataset rows. On ordinary dataset and local-source evals, 0 disables a configured cap; positive caps are rejected for registered datasets. Any explicit value is rejected for trace/response sources and reruns by eval ID.',
											args: [
												{
													name: 'max-samples',
												},
											],
										},
										{
											name: ['--name'],
											description: 'Name for this run. Defaults to the eval name plus a timestamp.',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--no-wait'],
											description: 'Submit the run and return immediately.',
										},
										{
											name: ['--path'],
											description: 'Directory holding azure.eval.yaml. Defaults to the path init used, then ./evals.',
											args: [
												{
													name: 'path',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint.',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--wait'],
											description: 'Block until the run reaches a terminal state.',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show an eval definition.',
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint.',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['finetuning'],
					description: 'Extension for Foundry Fine Tuning. (Preview)',
					subcommands: [
						{
							name: ['init'],
							description: 'Initialize a new AI Fine-tuning project. (Preview)',
							options: [
								{
									name: ['--from-job', '-j'],
									description: 'Clone configuration from an existing job ID',
									args: [
										{
											name: 'from-job',
										},
									],
								},
								{
									name: ['--project-endpoint', '-e'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--project-resource-id', '-p'],
									description: 'ARM resource ID of the Microsoft Foundry Project (e.g., /subscriptions/{sub}/resourceGroups/{rg}/providers/Microsoft.CognitiveServices/accounts/{account}/projects/{project})',
									args: [
										{
											name: 'project-resource-id',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
								{
									name: ['--template', '-t'],
									description: 'URL or path to a fine-tune job template',
									args: [
										{
											name: 'template',
										},
									],
								},
								{
									name: ['--working-directory', '-w'],
									description: 'Local path for project output',
									args: [
										{
											name: 'working-directory',
										},
									],
								},
							],
						},
						{
							name: ['jobs'],
							description: 'Manage fine-tuning jobs',
							subcommands: [
								{
									name: ['cancel'],
									description: 'Cancels a running or queued fine-tuning job.',
									options: [
										{
											name: ['--force'],
											description: 'Skip confirmation prompt',
											isDangerous: true,
										},
										{
											name: ['--id', '-i'],
											description: 'Job ID (required)',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
									],
								},
								{
									name: ['deploy'],
									description: 'Deploy a fine-tuned model to Azure Cognitive Services',
									options: [
										{
											name: ['--capacity', '-c'],
											description: 'Capacity units',
											args: [
												{
													name: 'capacity',
												},
											],
										},
										{
											name: ['--deployment-name', '-d'],
											description: 'Deployment name (required)',
											args: [
												{
													name: 'deployment-name',
												},
											],
										},
										{
											name: ['--job-id', '-i'],
											description: 'Fine-tuning job ID (required)',
											args: [
												{
													name: 'job-id',
												},
											],
										},
										{
											name: ['--model-format', '-m'],
											description: 'Model format',
											args: [
												{
													name: 'model-format',
												},
											],
										},
										{
											name: ['--no-wait'],
											description: 'Do not wait for deployment to complete',
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--sku', '-k'],
											description: 'SKU for deployment',
											args: [
												{
													name: 'sku',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--version', '-v'],
											description: 'Model version',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List fine-tuning jobs.',
									options: [
										{
											name: ['--after'],
											description: 'Pagination cursor',
											args: [
												{
													name: 'after',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: table, json',
											args: [
												{
													name: 'output',
												},
											],
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--top', '-t'],
											description: 'Number of jobs to return',
											args: [
												{
													name: 'top',
												},
											],
										},
									],
								},
								{
									name: ['pause'],
									description: 'Pauses a running fine-tuning job.',
									options: [
										{
											name: ['--id', '-i'],
											description: 'Job ID (required)',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
									],
								},
								{
									name: ['resume'],
									description: 'Resumes a paused fine-tuning job.',
									options: [
										{
											name: ['--id', '-i'],
											description: 'Job ID (required)',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Shows detailed information about a specific job.',
									options: [
										{
											name: ['--id', '-i'],
											description: 'Job ID (required)',
											args: [
												{
													name: 'id',
												},
											],
										},
										{
											name: ['--logs'],
											description: 'Include recent training logs',
										},
										{
											name: ['--output', '-o'],
											description: 'Output format: table, json, yaml',
											args: [
												{
													name: 'output',
												},
											],
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
									],
								},
								{
									name: ['submit'],
									description: 'Submit fine-tuning job.',
									options: [
										{
											name: ['--file', '-f'],
											description: 'Path to the config file.',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--model', '-m'],
											description: 'Base model to fine-tune. Overrides config file. Required if --file is not provided',
											args: [
												{
													name: 'model',
												},
											],
										},
										{
											name: ['--project-endpoint', '-e'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--seed', '-r'],
											description: 'Random seed for reproducibility of the job. If a seed is not specified, one will be generated for you. Overrides config file.',
											args: [
												{
													name: 'seed',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID (enables implicit init if environment not configured)',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--suffix', '-x'],
											description: 'An optional string of up to 64 characters that will be added to your fine-tuned model name. Overrides config file.',
											args: [
												{
													name: 'suffix',
												},
											],
										},
										{
											name: ['--training-file', '-t'],
											description: 'Training file ID or local path. Use \'local:\' prefix for local paths. Required if --file is not provided',
											args: [
												{
													name: 'training-file',
												},
											],
										},
										{
											name: ['--validation-file', '-v'],
											description: 'Validation file ID or local path. Use \'local:\' prefix for local paths.',
											args: [
												{
													name: 'validation-file',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint', '-e'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID (enables implicit init if environment not configured)',
									args: [
										{
											name: 'subscription',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Prints the version of the application',
						},
					],
				},
				{
					name: ['inspector'],
					description: 'Browser-based inspector UI for locally running Foundry agents.',
					subcommands: [
						{
							name: ['launch'],
							description: 'Launch the Agent Inspector UI in a browser, pointed at a local agent.',
							options: [
								{
									name: ['--conversation-id'],
									description: 'Optional explicit conversation ID for the SPA. If omitted, the SPA mints a fresh UUID.',
									args: [
										{
											name: 'conversation-id',
										},
									],
								},
								{
									name: ['--inspector-port'],
									description: 'Port the Agent Inspector UI listens on (default: 8087)',
									args: [
										{
											name: 'inspector-port',
										},
									],
								},
								{
									name: ['--port'],
									description: 'Localhost port of the agent the inspector targets (default: 8088)',
									args: [
										{
											name: 'port',
										},
									],
								},
								{
									name: ['--session-id'],
									description: 'Optional explicit session ID for the SPA. If omitted, the SPA mints a fresh UUID.',
									args: [
										{
											name: 'session-id',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['models'],
					description: 'Extension for managing custom models in Azure AI Foundry. (Preview)',
					subcommands: [
						{
							name: ['create'],
							description: 'Upload and register a custom model',
							options: [
								{
									name: ['--azcopy-path'],
									description: 'Path to azcopy binary (auto-detected if not provided)',
									args: [
										{
											name: 'azcopy-path',
										},
									],
								},
								{
									name: ['--base-model'],
									description: 'Base model identifier (e.g., FW-GPT-OSS-120B or full azureml:// URI). Required unless --weight-type is DraftModel.',
									args: [
										{
											name: 'base-model',
										},
									],
								},
								{
									name: ['--description'],
									description: 'Model description',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--lora-alpha'],
									description: 'LoRA scaling factor (alpha) — optional; if omitted, the value from the uploaded adapter_config.json is used',
									args: [
										{
											name: 'lora-alpha',
										},
									],
								},
								{
									name: ['--lora-dropout'],
									description: 'LoRA dropout rate used during training (informational)',
									args: [
										{
											name: 'lora-dropout',
										},
									],
								},
								{
									name: ['--lora-rank'],
									description: 'LoRA rank (r) — optional; if omitted, the value from the uploaded adapter_config.json is used',
									args: [
										{
											name: 'lora-rank',
										},
									],
								},
								{
									name: ['--lora-target-modules'],
									description: 'Comma-separated list of target modules (e.g., "q_proj,v_proj,k_proj,o_proj")',
									args: [
										{
											name: 'lora-target-modules',
										},
									],
								},
								{
									name: ['--name', '-n'],
									description: 'Model name (required)',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--no-wait'],
									description: 'Start async registration and return immediately with the operation URL',
								},
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--publisher'],
									description: 'Model publisher ID for catalog info (e.g., Fireworks)',
									args: [
										{
											name: 'publisher',
										},
									],
								},
								{
									name: ['--source'],
									description: 'Local path or remote URL to model files',
									args: [
										{
											name: 'source',
										},
									],
								},
								{
									name: ['--source-file'],
									description: 'Path to a file containing the source URL (useful for URLs with special characters)',
									args: [
										{
											name: 'source-file',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Model version',
									args: [
										{
											name: 'version',
										},
									],
								},
								{
									name: ['--weight-type'],
									description: 'Weight type (e.g., FullWeight, LoRA, DraftModel)',
									args: [
										{
											name: 'weight-type',
										},
									],
								},
							],
						},
						{
							name: ['custom'],
							description: 'Manage custom models in Azure AI Foundry',
							subcommands: [
								{
									name: ['create'],
									description: 'Upload and register a custom model',
									options: [
										{
											name: ['--azcopy-path'],
											description: 'Path to azcopy binary (auto-detected if not provided)',
											args: [
												{
													name: 'azcopy-path',
												},
											],
										},
										{
											name: ['--base-model'],
											description: 'Base model identifier (e.g., FW-GPT-OSS-120B or full azureml:// URI). Required unless --weight-type is DraftModel.',
											args: [
												{
													name: 'base-model',
												},
											],
										},
										{
											name: ['--description'],
											description: 'Model description',
											args: [
												{
													name: 'description',
												},
											],
										},
										{
											name: ['--lora-alpha'],
											description: 'LoRA scaling factor (alpha) — optional; if omitted, the value from the uploaded adapter_config.json is used',
											args: [
												{
													name: 'lora-alpha',
												},
											],
										},
										{
											name: ['--lora-dropout'],
											description: 'LoRA dropout rate used during training (informational)',
											args: [
												{
													name: 'lora-dropout',
												},
											],
										},
										{
											name: ['--lora-rank'],
											description: 'LoRA rank (r) — optional; if omitted, the value from the uploaded adapter_config.json is used',
											args: [
												{
													name: 'lora-rank',
												},
											],
										},
										{
											name: ['--lora-target-modules'],
											description: 'Comma-separated list of target modules (e.g., "q_proj,v_proj,k_proj,o_proj")',
											args: [
												{
													name: 'lora-target-modules',
												},
											],
										},
										{
											name: ['--name', '-n'],
											description: 'Model name (required)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--no-wait'],
											description: 'Start async registration and return immediately with the operation URL',
										},
										{
											name: ['--project-endpoint'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--publisher'],
											description: 'Model publisher ID for catalog info (e.g., Fireworks)',
											args: [
												{
													name: 'publisher',
												},
											],
										},
										{
											name: ['--source'],
											description: 'Local path or remote URL to model files',
											args: [
												{
													name: 'source',
												},
											],
										},
										{
											name: ['--source-file'],
											description: 'Path to a file containing the source URL (useful for URLs with special characters)',
											args: [
												{
													name: 'source-file',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Model version',
											args: [
												{
													name: 'version',
												},
											],
										},
										{
											name: ['--weight-type'],
											description: 'Weight type (e.g., FullWeight, LoRA, DraftModel)',
											args: [
												{
													name: 'weight-type',
												},
											],
										},
									],
								},
								{
									name: ['delete'],
									description: 'Delete a custom model',
									options: [
										{
											name: ['--force', '-f'],
											description: 'Skip confirmation prompt',
											isDangerous: true,
										},
										{
											name: ['--name', '-n'],
											description: 'Model name (required)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Model version',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List all custom models',
									options: [
										{
											name: ['--output', '-o'],
											description: 'Output format (table, json)',
											args: [
												{
													name: 'output',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--source-job-id'],
											description: 'Filter models by the training job that created them',
											args: [
												{
													name: 'source-job-id',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID',
											args: [
												{
													name: 'subscription',
												},
											],
										},
									],
								},
								{
									name: ['show'],
									description: 'Show details of a custom model',
									options: [
										{
											name: ['--name', '-n'],
											description: 'Model name (required)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format (table, json)',
											args: [
												{
													name: 'output',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Model version (defaults to latest)',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
								{
									name: ['update'],
									description: 'Update a custom model',
									options: [
										{
											name: ['--description'],
											description: 'New model description',
											args: [
												{
													name: 'description',
												},
											],
										},
										{
											name: ['--name', '-n'],
											description: 'Model name (required)',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'Output format (table, json)',
											args: [
												{
													name: 'output',
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--remove-tag'],
											description: 'Remove a tag by key; can be specified multiple times',
											isRepeatable: true,
											args: [
												{
													name: 'remove-tag',
												},
											],
										},
										{
											name: ['--set-tag'],
											description: 'Set a tag (key=value); can be specified multiple times',
											isRepeatable: true,
											args: [
												{
													name: 'set-tag',
												},
											],
										},
										{
											name: ['--subscription', '-s'],
											description: 'Azure subscription ID',
											args: [
												{
													name: 'subscription',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Model version',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a custom model',
							options: [
								{
									name: ['--force', '-f'],
									description: 'Skip confirmation prompt',
									isDangerous: true,
								},
								{
									name: ['--name', '-n'],
									description: 'Model name (required)',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Model version',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['init'],
							description: 'Initialize a new AI models project. (Preview)',
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--project-resource-id', '-p'],
									description: 'ARM resource ID of the Foundry project',
									args: [
										{
											name: 'project-resource-id',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List all custom models',
							options: [
								{
									name: ['--output', '-o'],
									description: 'Output format (table, json)',
									args: [
										{
											name: 'output',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--source-job-id'],
									description: 'Filter models by the training job that created them',
									args: [
										{
											name: 'source-job-id',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show details of a custom model',
							options: [
								{
									name: ['--name', '-n'],
									description: 'Model name (required)',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'Output format (table, json)',
									args: [
										{
											name: 'output',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Model version (defaults to latest)',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['update'],
							description: 'Update a custom model',
							options: [
								{
									name: ['--description'],
									description: 'New model description',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--name', '-n'],
									description: 'Model name (required)',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'Output format (table, json)',
									args: [
										{
											name: 'output',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL (e.g., https://account.services.ai.azure.com/api/projects/project-name)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--remove-tag'],
									description: 'Remove a tag by key; can be specified multiple times',
									isRepeatable: true,
									args: [
										{
											name: 'remove-tag',
										},
									],
								},
								{
									name: ['--set-tag'],
									description: 'Set a tag (key=value); can be specified multiple times',
									isRepeatable: true,
									args: [
										{
											name: 'set-tag',
										},
									],
								},
								{
									name: ['--subscription', '-s'],
									description: 'Azure subscription ID',
									args: [
										{
											name: 'subscription',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Model version',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['validate'],
							description: 'Check a local FullWeight model package for managed compute compatibility',
							options: [
								{
									name: ['--base-model'],
									description: 'Full azureml:// registry model ID with a version or label',
									args: [
										{
											name: 'base-model',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'Result format (text or json)',
									args: [
										{
											name: 'output',
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Azure AI Foundry project endpoint URL',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--save-payload'],
									description: 'Save the sensitive Assess body to a new file outside --source',
									args: [
										{
											name: 'save-payload',
										},
									],
								},
								{
									name: ['--source'],
									description: 'Local folder containing the model package',
									args: [
										{
											name: 'source',
										},
									],
								},
								{
									name: ['--target'],
									description: 'Validation target (managed-compute only)',
									args: [
										{
											name: 'target',
										},
									],
								},
								{
									name: ['--weight-type'],
									description: 'Model weight type (FullWeight only)',
									args: [
										{
											name: 'weight-type',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Prints the version of the application',
						},
					],
				},
				{
					name: ['project'],
					description: 'Manage Microsoft Foundry Project resources from your terminal.',
					subcommands: [
						{
							name: ['add'],
							description: 'Add or update a Microsoft Foundry project.',
							options: [
								{
									name: ['--acr-resource-id'],
									description: 'External registry ARM resource ID for --new-project source builds (same subscription; Bicep only; no migration)',
									args: [
										{
											name: 'acr-resource-id',
										},
									],
								},
								{
									name: ['--force'],
									description: 'Replace a different configured project',
									isDangerous: true,
								},
								{
									name: ['--infra'],
									description: 'Eject Bicep or Terraform infrastructure (optional value)',
									args: [
										{
											name: 'infra',
											isOptional: true,
										},
									],
								},
								{
									name: ['--new-project'],
									description: 'Create a new Foundry project',
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['default', 'json', 'none'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Existing Foundry project endpoint',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--project-id'],
									description: 'Existing Foundry project ARM resource ID',
									args: [
										{
											name: 'project-id',
										},
									],
								},
							],
						},
						{
							name: ['context'],
							description: 'Get the context of the azd project & environment.',
						},
						{
							name: ['deployment'],
							description: 'Manage managed model deployments for a Foundry project.',
							subcommands: [
								{
									name: ['add'],
									description: 'Add an azd-managed model deployment before ejection.',
									options: [
										{
											name: ['--capacity'],
											description: 'Deployment capacity',
											args: [
												{
													name: 'capacity',
												},
											],
										},
										{
											name: ['--force'],
											description: 'Replace a conflicting inline declaration',
											isDangerous: true,
										},
										{
											name: ['--location'],
											description: 'Deployment location',
											args: [
												{
													name: 'location',
												},
											],
										},
										{
											name: ['--model'],
											description: 'Model name or publisher/model',
											args: [
												{
													name: 'model',
												},
											],
										},
										{
											name: ['--name'],
											description: 'Deployment name',
											args: [
												{
													name: 'name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['default', 'json', 'none'],
												},
											],
										},
										{
											name: ['--sku'],
											description: 'Deployment SKU name',
											args: [
												{
													name: 'sku',
												},
											],
										},
										{
											name: ['--version'],
											description: 'Model version',
											args: [
												{
													name: 'version',
												},
											],
										},
									],
								},
							],
						},
						{
							name: ['set'],
							description: 'Persist a default Foundry project endpoint.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Display the currently resolved Foundry project endpoint.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
							],
						},
						{
							name: ['unset'],
							description: 'Clear the persisted Foundry project endpoint.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['routine'],
					description: 'Manage Microsoft Foundry Routines from your terminal.',
					subcommands: [
						{
							name: ['add'],
							description: 'Add or update a routine service in azure.yaml.',
							options: [
								{
									name: ['--file'],
									description: 'Path to a YAML or JSON routine manifest file',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['context'],
							description: 'Get the context of the azd project & environment.',
							options: [
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['create'],
							description: 'Create a new routine.',
							options: [
								{
									name: ['--action'],
									description: 'Action type: agent-response (default), agent-invoke',
									args: [
										{
											name: 'action',
										},
									],
								},
								{
									name: ['--agent-endpoint-id'],
									description: 'Agent endpoint ID (for agent-response or agent-invoke action)',
									args: [
										{
											name: 'agent-endpoint-id',
										},
									],
								},
								{
									name: ['--agent-name'],
									description: 'Project-scoped agent name (for agent-response or agent-invoke action)',
									args: [
										{
											name: 'agent-name',
										},
									],
								},
								{
									name: ['--at'],
									description: 'ISO 8601 datetime for timer trigger (e.g. \'2026-04-24T15:00:00Z\')',
									args: [
										{
											name: 'at',
										},
									],
								},
								{
									name: ['--connection-id'],
									description: 'Workspace connection ID (for github-issue trigger)',
									args: [
										{
											name: 'connection-id',
										},
									],
								},
								{
									name: ['--conversation-id'],
									description: 'Existing conversation to continue (for agent-response action, preview)',
									args: [
										{
											name: 'conversation-id',
										},
									],
								},
								{
									name: ['--cron'],
									description: '5-field cron expression for recurring trigger (minimum interval 5 minutes)',
									args: [
										{
											name: 'cron',
										},
									],
								},
								{
									name: ['--description'],
									description: 'Description for the routine',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--dispatch-identity'],
									description: 'Dispatch identity: agent (default) or creator',
									args: [
										{
											name: 'dispatch-identity',
										},
									],
								},
								{
									name: ['--enabled'],
									description: 'Whether the routine is enabled on creation',
								},
								{
									name: ['--event-name'],
									description: 'Provider-specific event name (for custom trigger)',
									args: [
										{
											name: 'event-name',
										},
									],
								},
								{
									name: ['--file'],
									description: 'Path to a YAML or JSON routine manifest file',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--force'],
									description: 'Overwrite an existing routine with the same name (upsert)',
									isDangerous: true,
								},
								{
									name: ['--issue-event'],
									description: 'GitHub issue event: opened or closed (for github-issue trigger)',
									args: [
										{
											name: 'issue-event',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--owner'],
									description: 'GitHub owner or organization (for github-issue trigger)',
									args: [
										{
											name: 'owner',
										},
									],
								},
								{
									name: ['--parameters'],
									description: 'Provider-specific trigger parameters as a JSON object (for custom trigger)',
									args: [
										{
											name: 'parameters',
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--provider'],
									description: 'External event provider (for custom trigger)',
									args: [
										{
											name: 'provider',
										},
									],
								},
								{
									name: ['--repository'],
									description: 'GitHub repository name (for github-issue trigger)',
									args: [
										{
											name: 'repository',
										},
									],
								},
								{
									name: ['--session-id'],
									description: 'Existing session to continue (for agent-invoke action)',
									args: [
										{
											name: 'session-id',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--time-zone'],
									description: 'Time zone for the recurring trigger (e.g. \'America/New_York\')',
									args: [
										{
											name: 'time-zone',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
								{
									name: ['--trigger'],
									description: 'Trigger type: timer, recurring, github-issue, or custom (required unless --file is used)',
									args: [
										{
											name: 'trigger',
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a routine.',
							options: [
								{
									name: ['--force'],
									description: 'Skip confirmation prompt (required in --no-prompt mode)',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['disable'],
							description: 'Disable a routine.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['dispatch'],
							description: 'Manually trigger a routine.',
							options: [
								{
									name: ['--async'],
									description: 'Suppress descriptive output; useful for scripting',
								},
								{
									name: ['--input'],
									description: 'Payload sent to the routine dispatch. If the value parses as JSON, it is forwarded as that JSON value (object, array, number, boolean, or null); otherwise it is forwarded as a plain string.',
									args: [
										{
											name: 'input',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['enable'],
							description: 'Enable a routine.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List all routines in the Foundry project.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['run'],
							description: 'Manage routine run history.',
							subcommands: [
								{
									name: ['list'],
									description: 'List runs for a routine.',
									options: [
										{
											name: ['--filter'],
											description: 'OData filter expression',
											args: [
												{
													name: 'filter',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['json', 'table'],
												},
											],
										},
										{
											name: ['--project-endpoint', '-p'],
											description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
										{
											name: ['--tenant-id'],
											description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
											args: [
												{
													name: 'tenant-id',
												},
											],
										},
										{
											name: ['--timeout'],
											description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
											args: [
												{
													name: 'timeout',
												},
											],
										},
										{
											name: ['--top'],
											description: 'Maximum total number of runs to return (0 = no cap)',
											args: [
												{
													name: 'top',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show details of a routine.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['update'],
							description: 'Update an existing routine.',
							options: [
								{
									name: ['--agent-endpoint-id'],
									description: 'New agent endpoint ID',
									args: [
										{
											name: 'agent-endpoint-id',
										},
									],
								},
								{
									name: ['--agent-name'],
									description: 'New project-scoped agent name',
									args: [
										{
											name: 'agent-name',
										},
									],
								},
								{
									name: ['--at'],
									description: 'New ISO 8601 datetime (timer trigger only)',
									args: [
										{
											name: 'at',
										},
									],
								},
								{
									name: ['--connection-id'],
									description: 'New workspace connection ID (github-issue trigger only)',
									args: [
										{
											name: 'connection-id',
										},
									],
								},
								{
									name: ['--conversation-id'],
									description: 'New conversation to continue (preview)',
									args: [
										{
											name: 'conversation-id',
										},
									],
								},
								{
									name: ['--cron'],
									description: 'New cron expression (recurring trigger only)',
									args: [
										{
											name: 'cron',
										},
									],
								},
								{
									name: ['--description'],
									description: 'New description for the routine',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--event-name'],
									description: 'New event name (custom trigger only)',
									args: [
										{
											name: 'event-name',
										},
									],
								},
								{
									name: ['--file'],
									description: 'Path to a YAML/JSON manifest; merged fields win unless overridden by flags',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--issue-event'],
									description: 'New GitHub issue event: opened or closed (github-issue trigger only)',
									args: [
										{
											name: 'issue-event',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--owner'],
									description: 'New GitHub owner (github-issue trigger only)',
									args: [
										{
											name: 'owner',
										},
									],
								},
								{
									name: ['--parameters'],
									description: 'New parameters JSON object (custom trigger only)',
									args: [
										{
											name: 'parameters',
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--provider'],
									description: 'New external provider (custom trigger only)',
									args: [
										{
											name: 'provider',
										},
									],
								},
								{
									name: ['--repository'],
									description: 'New GitHub repository (github-issue trigger only)',
									args: [
										{
											name: 'repository',
										},
									],
								},
								{
									name: ['--session-id'],
									description: 'New session to continue',
									args: [
										{
											name: 'session-id',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--time-zone'],
									description: 'New time zone (recurring trigger only)',
									args: [
										{
											name: 'time-zone',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for remote operations only (not add, context, or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--tenant-id'],
									description: 'Tenant ID for Azure authentication on remote routine commands (overrides azd context)',
									args: [
										{
											name: 'tenant-id',
										},
									],
								},
								{
									name: ['--timeout'],
									description: 'HTTP request timeout override (for example, 2m or 90s). Defaults to 30s for reads and 2m0s for writes. Not supported by add, context, or version.',
									args: [
										{
											name: 'timeout',
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['skill'],
					description: 'Manage Microsoft Foundry skills (reusable agent behavioral guidelines) from your terminal.',
					subcommands: [
						{
							name: ['add'],
							description: 'Add or update a Foundry skill service in azure.yaml.',
							options: [
								{
									name: ['--description'],
									description: 'Inline mode: required human-readable summary of the skill',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--file'],
									description: 'Path to SKILL.md, a .zip package, or a directory containing SKILL.md at its root',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--instructions'],
									description: 'Inline mode: required Markdown body defining skill behavior (literal text, not a file path)',
									args: [
										{
											name: 'instructions',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['context'],
							description: 'Get the context of the azd project & environment.',
							options: [
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['create'],
							description: 'Create a new Foundry skill.',
							options: [
								{
									name: ['--description'],
									description: 'Inline mode: human-readable summary of the skill',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--file'],
									description: 'Path to SKILL.md (.md), a ZIP package (.zip), or a directory containing SKILL.md at its root',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--force'],
									description: 'Delete an existing skill of the same name before creating',
									isDangerous: true,
								},
								{
									name: ['--instructions'],
									description: 'Inline mode: Markdown body defining skill behavior',
									args: [
										{
											name: 'instructions',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a Foundry skill.',
							options: [
								{
									name: ['--force'],
									description: 'Skip the confirmation prompt',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['download'],
							description: 'Download a Foundry skill package.',
							options: [
								{
									name: ['--force'],
									description: 'Overwrite existing files in --output-dir',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--output-dir'],
									description: 'Directory to write the extracted skill (default: ./.agents/skills/<name>/)',
									args: [
										{
											name: 'output-dir',
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--raw'],
									description: 'Skip extraction; write the zip archive as-is to --output-dir',
								},
								{
									name: ['--version'],
									description: 'Download a specific version (defaults to the skill\'s default_version)',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List Foundry skills in the project.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show metadata for a Foundry skill.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['update'],
							description: 'Create a new default version for a Foundry skill.',
							options: [
								{
									name: ['--description'],
									description: 'New human-readable summary for the next version',
									args: [
										{
											name: 'description',
										},
									],
								},
								{
									name: ['--file'],
									description: 'Path to a SKILL.md file, a .zip archive, or a directory whose contents become the next version. Archives and directories must contain a SKILL.md at the root.',
									args: [
										{
											name: 'file',
										},
									],
								},
								{
									name: ['--instructions'],
									description: 'New Markdown instructions body for the next version',
									args: [
										{
											name: 'instructions',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json', 'table'],
										},
									],
								},
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--set-default-version'],
									description: 'Set the skill\'s default_version to an existing version without uploading new content',
									args: [
										{
											name: 'set-default-version',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Print the extension version.',
							options: [
								{
									name: ['--project-endpoint', '-p'],
									description: 'Foundry project endpoint URL for skill operations only (not context or version)',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
					],
				},
				{
					name: ['toolbox'],
					description: 'Manage Microsoft Foundry Toolboxes from your terminal.',
					subcommands: [
						{
							name: ['add'],
							description: 'Add a reference to a local toolbox definition.',
							subcommands: [
								{
									name: ['connection'],
									description: 'Add a connection reference to toolbox.yaml.',
									options: [
										{
											name: ['--file'],
											description: 'Path to the local toolbox definition.',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--index'],
											description: 'Search index name used by a CognitiveSearch connection.',
											args: [
												{
													name: 'index',
												},
											],
										},
										{
											name: ['--instance-name'],
											description: 'Custom search configuration used by a GroundingWithCustomSearch connection.',
											args: [
												{
													name: 'instance-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['skill'],
									description: 'Add a skill reference to toolbox.yaml.',
									options: [
										{
											name: ['--file'],
											description: 'Path to the local toolbox definition.',
											args: [
												{
													name: 'file',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['connection'],
							description: 'Manage the connection-backed tools attached to a toolbox.',
							subcommands: [
								{
									name: ['add'],
									description: 'Attach one or more connections to a toolbox.',
									options: [
										{
											name: ['--from-file'],
											description: 'Path to a JSON/YAML file describing the connections to add (see --help for the file shape).',
											args: [
												{
													name: 'from-file',
												},
											],
										},
										{
											name: ['--from-version'],
											description: 'Version to branch the new version from (defaults to the latest version).',
											args: [
												{
													name: 'from-version',
												},
											],
										},
										{
											name: ['--index'],
											description: 'Search index name. Only valid for CognitiveSearch (Azure AI Search) connections; required there.',
											args: [
												{
													name: 'index',
												},
											],
										},
										{
											name: ['--instance-name'],
											description: 'Bing custom-search configuration name. Only valid for GroundingWithCustomSearch connections; required there.',
											args: [
												{
													name: 'instance-name',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List the connection-backed tools attached to a toolbox.',
									options: [
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['remove'],
									description: 'Detach one or more connections from a toolbox.',
									options: [
										{
											name: ['--force'],
											description: 'Skip confirmation prompts and apply the removal immediately.',
											isDangerous: true,
										},
										{
											name: ['--from-version'],
											description: 'Version to branch the new version from (defaults to the latest version).',
											args: [
												{
													name: 'from-version',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['create'],
							description: 'Create a toolbox and its initial version from a file.',
							options: [
								{
									name: ['--from-file'],
									description: 'Path to a JSON/YAML file describing the initial version (see --help for the file shape).',
									args: [
										{
											name: 'from-file',
										},
									],
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['table', 'json'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['delete'],
							description: 'Delete a toolbox or a single version.',
							options: [
								{
									name: ['--force'],
									description: 'Skip confirmation prompts and override safety checks where allowed.',
									isDangerous: true,
								},
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['table', 'json'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Delete a single version instead of the whole toolbox.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List toolboxes on the project.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['table', 'json'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['publish'],
							description: 'Set the default version for a toolbox.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['table', 'json'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['show'],
							description: 'Show a toolbox version, including its computed MCP endpoint.',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['table', 'json'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
								{
									name: ['--version'],
									description: 'Specific version to show. Defaults to the server\'s default version.',
									args: [
										{
											name: 'version',
										},
									],
								},
							],
						},
						{
							name: ['skill'],
							description: 'Manage skill references attached to a toolbox.',
							subcommands: [
								{
									name: ['add'],
									description: 'Attach one or more skill references to a toolbox.',
									options: [
										{
											name: ['--from-file'],
											description: 'Path to a JSON/YAML file listing skills to attach (skills[] block).',
											args: [
												{
													name: 'from-file',
												},
											],
										},
										{
											name: ['--from-version'],
											description: 'Version to branch the new version from (defaults to the latest version).',
											args: [
												{
													name: 'from-version',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['list'],
									description: 'List the skill references attached to a toolbox.',
									options: [
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
								{
									name: ['remove'],
									description: 'Detach one or more skill references from a toolbox.',
									options: [
										{
											name: ['--force'],
											description: 'Skip confirmation prompts and apply the removal immediately.',
											isDangerous: true,
										},
										{
											name: ['--from-version'],
											description: 'Version to branch the new version from (defaults to the latest version).',
											args: [
												{
													name: 'from-version',
												},
											],
										},
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['version'],
							description: 'Display the extension version',
							options: [
								{
									name: ['--output', '-o'],
									description: 'The output format',
									args: [
										{
											name: 'output',
											suggestions: ['json'],
										},
									],
								},
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
						{
							name: ['versions'],
							description: 'Inspect toolbox versions.',
							subcommands: [
								{
									name: ['list'],
									description: 'List published versions for a toolbox.',
									options: [
										{
											name: ['--output', '-o'],
											description: 'The output format',
											args: [
												{
													name: 'output',
													suggestions: ['table', 'json'],
												},
											],
										},
										{
											name: ['--project-endpoint'],
											description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
											args: [
												{
													name: 'project-endpoint',
												},
											],
										},
									],
								},
							],
							options: [
								{
									name: ['--project-endpoint'],
									description: 'Foundry project endpoint URL for remote operations only (not local add or extension version).',
									args: [
										{
											name: 'project-endpoint',
										},
									],
								},
							],
						},
					],
				},
			],
		},
		{
			name: ['appservice'],
			description: 'Extension for managing Azure App Service resources.',
			subcommands: [
				{
					name: ['swap'],
					description: 'Swap deployment slots for an App Service.',
					options: [
						{
							name: ['--dst'],
							description: 'The destination slot name. Use \'production\' for main app.',
							args: [
								{
									name: 'dst',
								},
							],
						},
						{
							name: ['--service'],
							description: 'The name of the service to swap slots for.',
							args: [
								{
									name: 'service',
								},
							],
						},
						{
							name: ['--src'],
							description: 'The source slot name. Use \'production\' for main app.',
							args: [
								{
									name: 'src',
								},
							],
						},
					],
				},
				{
					name: ['version'],
					description: 'Display the version of the extension.',
				},
			],
		},
		{
			name: ['auth'],
			description: 'Authenticate with Azure.',
			subcommands: [
				{
					name: ['login'],
					description: 'Log in to Azure.',
					options: [
						{
							name: ['--check-status'],
							description: 'Checks the log-in status instead of logging in.',
						},
						{
							name: ['--client-certificate'],
							description: 'The path to the client certificate for the service principal to authenticate with.',
							args: [
								{
									name: 'client-certificate',
								},
							],
						},
						{
							name: ['--client-id'],
							description: 'The client id for the service principal to authenticate with.',
							args: [
								{
									name: 'client-id',
								},
							],
						},
						{
							name: ['--client-secret'],
							description: 'The client secret for the service principal to authenticate with. Set to the empty string to read the value from the console.',
							args: [
								{
									name: 'client-secret',
								},
							],
						},
						{
							name: ['--federated-credential-provider'],
							description: 'The provider to use to acquire a federated token to authenticate with. Supported values: github, azure-pipelines, oidc',
							args: [
								{
									name: 'federated-credential-provider',
									suggestions: ['github', 'azure-pipelines', 'oidc'],
								},
							],
						},
						{
							name: ['--managed-identity'],
							description: 'Use a managed identity to authenticate.',
						},
						{
							name: ['--redirect-port'],
							description: 'Choose the port to be used as part of the redirect URI during interactive login.',
							args: [
								{
									name: 'redirect-port',
								},
							],
						},
						{
							name: ['--tenant-id'],
							description: 'The tenant id or domain name to authenticate with.',
							args: [
								{
									name: 'tenant-id',
								},
							],
						},
						{
							name: ['--use-device-code'],
							description: 'When true, log in by using a device code instead of a browser.',
						},
					],
				},
				{
					name: ['logout'],
					description: 'Log out of Azure.',
				},
				{
					name: ['status'],
					description: 'Show the current authentication status.',
				},
			],
		},
		{
			name: ['coding-agent'],
			description: 'This extension configures GitHub Copilot Coding Agent access to Azure',
			subcommands: [
				{
					name: ['config'],
					description: 'Configure the GitHub Copilot coding agent to access Azure resources via the Azure MCP',
					options: [
						{
							name: ['--branch-name'],
							description: 'The branch name to use when pushing changes to the copilot-setup-steps.yml',
							args: [
								{
									name: 'branch-name',
								},
							],
						},
						{
							name: ['--github-host-name'],
							description: 'The hostname to use with GitHub commands',
							args: [
								{
									name: 'github-host-name',
								},
							],
						},
						{
							name: ['--managed-identity-name'],
							description: 'The name to use for the managed identity, if created.',
							args: [
								{
									name: 'managed-identity-name',
								},
							],
						},
						{
							name: ['--remote-name'],
							description: 'The name of the git remote where the Copilot Coding Agent will run (ex: <owner>/<repo>)',
							args: [
								{
									name: 'remote-name',
								},
							],
						},
						{
							name: ['--roles'],
							description: 'The roles to assign to the service principal or managed identity. By default, the service principal or managed identity will be granted the Reader role.',
							isRepeatable: true,
							args: [
								{
									name: 'roles',
								},
							],
						},
					],
				},
				{
					name: ['version'],
					description: 'Prints the version of the application',
				},
			],
		},
		{
			name: ['completion'],
			description: 'Generate shell completion scripts.',
			subcommands: [
				{
					name: ['bash'],
					description: 'Generate bash completion script.',
				},
				{
					name: ['fig'],
					description: 'Generate Fig autocomplete spec.',
					options: [
						{
							name: ['--include-help-subcommands'],
							description: 'Include subcommands under the help command in the Fig spec',
						},
					],
				},
				{
					name: ['fish'],
					description: 'Generate fish completion script.',
				},
				{
					name: ['powershell'],
					description: 'Generate PowerShell completion script.',
				},
				{
					name: ['zsh'],
					description: 'Generate zsh completion script.',
				},
			],
		},
		{
			name: ['concurx'],
			description: 'Concurrent execution for azd deployment',
			subcommands: [
				{
					name: ['up'],
					description: 'Runs azd up in concurrent mode',
				},
				{
					name: ['version'],
					description: 'Prints the version of the application',
				},
			],
		},
		{
			name: ['config'],
			description: 'Manage azd configurations (ex: default Azure subscription, location).',
			subcommands: [
				{
					name: ['get'],
					description: 'Gets a configuration.',
					args: {
						name: 'path',
						generators: azdGenerators.listConfigKeys,
					},
				},
				{
					name: ['list-alpha'],
					description: 'Display the list of available features in alpha stage.',
				},
				{
					name: ['options'],
					description: 'List all available configuration settings.',
				},
				{
					name: ['reset'],
					description: 'Resets configuration to default.',
					options: [
						{
							name: ['--force', '-f'],
							description: 'Force reset without confirmation.',
							isDangerous: true,
						},
					],
				},
				{
					name: ['set'],
					description: 'Sets a configuration.',
					args: [
						{
							name: 'path',
							generators: azdGenerators.listConfigKeys,
						},
						{
							name: 'value',
						},
					],
				},
				{
					name: ['show'],
					description: 'Show all the configuration values.',
				},
				{
					name: ['sub-filter'],
					description: 'Manage subscription filters for tenant-scoped subscription prompts.',
					subcommands: [
						{
							name: ['remove'],
							description: 'Remove a saved subscription filter for a tenant.',
						},
						{
							name: ['set'],
							description: 'Set a subscription filter for a tenant.',
						},
					],
				},
				{
					name: ['unset'],
					description: 'Unsets a configuration.',
					args: {
						name: 'path',
						generators: azdGenerators.listConfigKeys,
					},
				},
			],
		},
		{
			name: ['copilot'],
			description: 'Manage GitHub Copilot agent settings. (Preview)',
			subcommands: [
				{
					name: ['consent'],
					description: 'Manage tool consent.',
					subcommands: [
						{
							name: ['grant'],
							description: 'Grant consent trust rules.',
							options: [
								{
									name: ['--action'],
									description: 'Action type: \'all\' or \'readonly\'',
									args: [
										{
											name: 'action',
											suggestions: ['all', 'readonly'],
										},
									],
								},
								{
									name: ['--global'],
									description: 'Apply globally to all servers',
								},
								{
									name: ['--operation'],
									description: 'Operation type: \'tool\' or \'sampling\'',
									args: [
										{
											name: 'operation',
											suggestions: ['tool', 'sampling'],
										},
									],
								},
								{
									name: ['--permission'],
									description: 'Permission: \'allow\', \'deny\', or \'prompt\'',
									args: [
										{
											name: 'permission',
											suggestions: ['allow', 'deny', 'prompt'],
										},
									],
								},
								{
									name: ['--scope'],
									description: 'Rule scope: \'global\', or \'project\'',
									args: [
										{
											name: 'scope',
											suggestions: ['global', 'project'],
										},
									],
								},
								{
									name: ['--server'],
									description: 'Server name',
									args: [
										{
											name: 'server',
										},
									],
								},
								{
									name: ['--tool'],
									description: 'Specific tool name (requires --server)',
									args: [
										{
											name: 'tool',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List consent rules.',
							options: [
								{
									name: ['--action'],
									description: 'Action type to filter by (all, readonly)',
									args: [
										{
											name: 'action',
											suggestions: ['all', 'readonly'],
										},
									],
								},
								{
									name: ['--operation'],
									description: 'Operation to filter by (tool, sampling)',
									args: [
										{
											name: 'operation',
											suggestions: ['tool', 'sampling'],
										},
									],
								},
								{
									name: ['--permission'],
									description: 'Permission to filter by (allow, deny, prompt)',
									args: [
										{
											name: 'permission',
											suggestions: ['allow', 'deny', 'prompt'],
										},
									],
								},
								{
									name: ['--scope'],
									description: 'Consent scope to filter by (global, project). If not specified, lists rules from all scopes.',
									args: [
										{
											name: 'scope',
											suggestions: ['global', 'project'],
										},
									],
								},
								{
									name: ['--target'],
									description: 'Specific target to operate on (server/tool format)',
									args: [
										{
											name: 'target',
										},
									],
								},
							],
						},
						{
							name: ['revoke'],
							description: 'Revoke consent rules.',
							options: [
								{
									name: ['--action'],
									description: 'Action type to filter by (all, readonly)',
									args: [
										{
											name: 'action',
											suggestions: ['all', 'readonly'],
										},
									],
								},
								{
									name: ['--operation'],
									description: 'Operation to filter by (tool, sampling)',
									args: [
										{
											name: 'operation',
											suggestions: ['tool', 'sampling'],
										},
									],
								},
								{
									name: ['--permission'],
									description: 'Permission to filter by (allow, deny, prompt)',
									args: [
										{
											name: 'permission',
											suggestions: ['allow', 'deny', 'prompt'],
										},
									],
								},
								{
									name: ['--scope'],
									description: 'Consent scope to filter by (global, project). If not specified, revokes rules from all scopes.',
									args: [
										{
											name: 'scope',
											suggestions: ['global', 'project'],
										},
									],
								},
								{
									name: ['--target'],
									description: 'Specific target to operate on (server/tool format)',
									args: [
										{
											name: 'target',
										},
									],
								},
							],
						},
					],
				},
			],
		},
		{
			name: ['demo'],
			description: 'This extension provides examples of the azd extension framework.',
			subcommands: [
				{
					name: ['ai'],
					description: 'Interactive AI model discovery, deployment, and quota demos.',
					subcommands: [
						{
							name: ['deployment'],
							description: 'Select model/version/SKU/capacity and resolve a valid deployment configuration.',
						},
						{
							name: ['models'],
							description: 'Browse available AI models interactively.',
						},
						{
							name: ['quota'],
							description: 'View usage meters and limits for a selected location.',
						},
					],
				},
				{
					name: ['colors', 'colours'],
					description: 'Displays all ASCII colors with their standard and high-intensity variants.',
				},
				{
					name: ['config'],
					description: 'Set up monitoring configuration for the project and services',
				},
				{
					name: ['context'],
					description: 'Get the context of the azd project & environment.',
				},
				{
					name: ['copilot'],
					description: 'Interactive Copilot chat loop demonstrating the CopilotService gRPC API.',
					options: [
						{
							name: ['--mode'],
							description: 'Agent mode (autopilot, interactive, plan)',
							args: [
								{
									name: 'mode',
								},
							],
						},
						{
							name: ['--model'],
							description: 'Model to use (empty = default)',
							args: [
								{
									name: 'model',
								},
							],
						},
						{
							name: ['--reasoning-effort'],
							description: 'Reasoning effort level (low, medium, high)',
							args: [
								{
									name: 'reasoning-effort',
								},
							],
						},
						{
							name: ['--resume'],
							description: 'Resume an existing session',
						},
						{
							name: ['--system-message'],
							description: 'Custom system message',
							args: [
								{
									name: 'system-message',
								},
							],
						},
					],
				},
				{
					name: ['gh-url-parse'],
					description: 'Parse a GitHub URL and extract repository information.',
				},
				{
					name: ['listen'],
					description: 'Starts the extension and listens for events.',
				},
				{
					name: ['mcp'],
					description: 'MCP server commands for demo extension',
					subcommands: [
						{
							name: ['start'],
							description: 'Start MCP server with demo tools',
						},
					],
				},
				{
					name: ['prompt'],
					description: 'Examples of prompting the user for input.',
				},
				{
					name: ['version'],
					description: 'Prints the version of the application',
				},
			],
		},
		{
			name: ['deploy'],
			description: 'Deploy your project code to Azure.',
			options: [
				{
					name: ['--all'],
					description: 'Deploys all services that are listed in azure.yaml',
				},
				{
					name: ['--from-package'],
					description: 'Deploys the packaged service located at the provided path. Supports zipped file packages (file path) or container images (image tag).',
					args: [
						{
							name: 'file-path|image-tag',
						},
					],
				},
				{
					name: ['--preview'],
					description: 'Preview changes to services without deploying them.',
				},
				{
					name: ['--timeout'],
					description: 'Maximum time in seconds for azd to wait for each service deployment. This stops azd from waiting but does not cancel the Azure-side deployment. (default: 1200)',
					args: [
						{
							name: 'timeout',
						},
					],
				},
			],
			args: {
				name: 'service',
				isOptional: true,
			},
		},
		{
			name: ['down'],
			description: 'Delete your project\'s Azure resources.',
			options: [
				{
					name: ['--force'],
					description: 'Does not require confirmation before it deletes resources.',
					isDangerous: true,
				},
				{
					name: ['--purge'],
					description: 'Does not require confirmation before it permanently deletes resources that are soft-deleted by default (for example, key vaults).',
					isDangerous: true,
				},
			],
			args: {
				name: 'layer',
				isOptional: true,
			},
		},
		{
			name: ['env'],
			description: 'Manage environments (ex: default environment, environment variables).',
			subcommands: [
				{
					name: ['config'],
					description: 'Manage environment configuration (ex: stored in .azure/<environment>/config.json).',
					subcommands: [
						{
							name: ['get'],
							description: 'Gets a configuration value from the environment.',
							args: {
								name: 'path',
							},
						},
						{
							name: ['set'],
							description: 'Sets a configuration value in the environment.',
							args: [
								{
									name: 'path',
								},
								{
									name: 'value',
								},
							],
						},
						{
							name: ['unset'],
							description: 'Unsets a configuration value in the environment.',
							args: {
								name: 'path',
							},
						},
					],
				},
				{
					name: ['get-value'],
					description: 'Get specific environment value.',
					args: {
						name: 'keyName',
						generators: azdGenerators.listEnvironmentVariables,
					},
				},
				{
					name: ['get-values'],
					description: 'Get all environment values.',
				},
				{
					name: ['list', 'ls'],
					description: 'List environments.',
				},
				{
					name: ['new'],
					description: 'Create a new environment and set it as the default.',
					options: [
						{
							name: ['--location', '-l'],
							description: 'Azure location for the new environment',
							args: [
								{
									name: 'location',
								},
							],
						},
						{
							name: ['--subscription'],
							description: 'ID of an Azure subscription to use for the new environment',
							args: [
								{
									name: 'subscription',
								},
							],
						},
					],
					args: {
						name: 'environment',
					},
				},
				{
					name: ['refresh'],
					description: 'Refresh environment values by using information from a previous infrastructure provision.',
					options: [
						{
							name: ['--hint'],
							description: 'Hint to help identify the environment to refresh',
							args: [
								{
									name: 'hint',
								},
							],
						},
						{
							name: ['--layer'],
							description: 'Provisioning layer to refresh the environment from.',
							args: [
								{
									name: 'layer',
								},
							],
						},
					],
					args: {
						name: 'environment',
					},
				},
				{
					name: ['remove', 'rm'],
					description: 'Remove an environment.',
					options: [
						{
							name: ['--force'],
							description: 'Skips confirmation before performing removal.',
							isDangerous: true,
						},
					],
					args: {
						name: 'environment',
					},
				},
				{
					name: ['select'],
					description: 'Set the default environment.',
					args: {
						name: 'environment',
						isOptional: true,
						generators: azdGenerators.listEnvironments,
					},
				},
				{
					name: ['set'],
					description: 'Set one or more environment values.',
					options: [
						{
							name: ['--file'],
							description: 'Path to .env formatted file to load environment values from.',
							args: [
								{
									name: 'file',
								},
							],
						},
					],
					args: [
						{
							name: 'key',
							isOptional: true,
						},
						{
							name: 'value',
							isOptional: true,
						},
					],
				},
				{
					name: ['set-secret'],
					description: 'Set a name as a reference to a Key Vault secret in the environment.',
					args: {
						name: 'name',
					},
				},
				{
					name: ['unset'],
					description: 'Remove one or more keys from an environment. (Beta)',
					options: [
						{
							name: ['--force'],
							description: 'Skips removal confirmation and automatically attempts restoration if saving fails.',
							isDangerous: true,
						},
					],
					args: {
						name: 'key',
						isVariadic: true,
						generators: azdGenerators.listEnvironmentVariablesForUnset,
					},
				},
			],
		},
		{
			name: ['exec'],
			description: 'Execute commands and scripts with azd environment context.',
			options: [
				{
					name: ['--interactive', '-i'],
					description: 'Run in interactive mode (connect stdin)',
				},
				{
					name: ['--shell', '-s'],
					description: 'Shell to use (bash, sh, zsh, pwsh, powershell, cmd). Auto-detected if not specified. Also disambiguates inline commands that contain script-like path arguments.',
					args: [
						{
							name: 'shell',
						},
					],
				},
			],
			args: [
				{
					name: 'command',
					isOptional: true,
				},
				{
					name: 'args',
					isOptional: true,
					isVariadic: true,
				},
				{
					name: 'script-args',
					isVariadic: true,
				},
			],
		},
		{
			name: ['extension', 'ext'],
			description: 'Manage azd extensions.',
			subcommands: [
				{
					name: ['install'],
					description: 'Installs specified extensions.',
					options: [
						{
							name: ['--force', '-f'],
							description: 'Force installation, including downgrades and reinstalls',
							isDangerous: true,
						},
						{
							name: ['--no-dependencies'],
							description: 'Install only the specified extension(s) without installing their declared dependencies',
						},
						{
							name: ['--source', '-s'],
							description: 'The extension source to use for installs. Accepts a registered source name or a registry location (URL or file path) to register and install from.',
							args: [
								{
									name: 'source',
								},
							],
						},
						{
							name: ['--version', '-v'],
							description: 'The version of the extension to install. Cannot be used with an extension bundle',
							args: [
								{
									name: 'version',
								},
							],
						},
					],
					args: {
						name: 'extension-id|bundle-path-or-url',
						generators: [azdGenerators.listExtensions, filepaths({ extensions: ['zip'] })],
					},
				},
				{
					name: ['list'],
					description: 'List available extensions.',
					options: [
						{
							name: ['--installed'],
							description: 'List installed extensions',
						},
						{
							name: ['--source', '-s'],
							description: 'Filter extensions by registered source name or registry location (URL or file path).',
							args: [
								{
									name: 'source',
								},
							],
						},
						{
							name: ['--tags'],
							description: 'Filter extensions by tags',
							isRepeatable: true,
							args: [
								{
									name: 'tags',
								},
							],
						},
					],
				},
				{
					name: ['show'],
					description: 'Show details for a specific extension.',
					options: [
						{
							name: ['--source', '-s'],
							description: 'The registered source name or registry location (URL or file path) to use.',
							args: [
								{
									name: 'source',
								},
							],
						},
					],
					args: {
						name: 'extension-id',
						generators: azdGenerators.listExtensions,
					},
				},
				{
					name: ['source'],
					description: 'View and manage extension sources',
					subcommands: [
						{
							name: ['add'],
							description: 'Add an extension source with the specified name',
							options: [
								{
									name: ['--location', '-l'],
									description: 'The location of the extension source',
									args: [
										{
											name: 'location',
										},
									],
								},
								{
									name: ['--name', '-n'],
									description: 'The source name: 1-64 lowercase letters, digits, hyphens, or underscores.',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--type', '-t'],
									description: 'The type of the extension source. Supported types are \'file\' and \'url\'',
									args: [
										{
											name: 'type',
										},
									],
								},
							],
						},
						{
							name: ['list'],
							description: 'List extension sources',
						},
						{
							name: ['remove'],
							description: 'Remove an extension source with the specified name',
							args: {
								name: 'name',
							},
						},
						{
							name: ['validate'],
							description: 'Validate an extension source\'s registry.json file.',
							options: [
								{
									name: ['--strict'],
									description: 'Enable strict validation (require checksums)',
								},
							],
							args: {
								name: 'name-or-path-or-url',
							},
						},
					],
				},
				{
					name: ['uninstall'],
					description: 'Uninstall specified extensions.',
					options: [
						{
							name: ['--all'],
							description: 'Uninstall all installed extensions',
						},
						{
							name: ['--force', '-f'],
							description: 'Uninstall even if other installed extensions depend on it',
							isDangerous: true,
						},
						{
							name: ['--no-dependencies'],
							description: 'Keep dependencies installed for the removed extensions',
						},
					],
					args: {
						name: 'extension-id',
						isOptional: true,
						isVariadic: true,
						generators: azdGenerators.listInstalledExtensions,
					},
				},
				{
					name: ['update', 'upgrade'],
					description: 'Update installed extensions to the latest version.',
					options: [
						{
							name: ['--all'],
							description: 'Update all installed extensions',
						},
						{
							name: ['--no-dependency-updates'],
							description: 'Do not update dependencies when updating an extension that has dependencies',
						},
						{
							name: ['--source', '-s'],
							description: 'The registered source name or registry location (URL or file path) to use for updates.',
							args: [
								{
									name: 'source',
								},
							],
						},
						{
							name: ['--version', '-v'],
							description: 'The version of the extension to update to',
							args: [
								{
									name: 'version',
								},
							],
						},
					],
					args: {
						name: 'extension-id',
						isOptional: true,
						generators: azdGenerators.listInstalledExtensions,
					},
				},
			],
		},
		{
			name: ['hooks'],
			description: 'Develop, test and run hooks for a project.',
			subcommands: [
				{
					name: ['run'],
					description: 'Runs the specified hook for the project, provisioning layers, and services',
					options: [
						{
							name: ['--layer'],
							description: 'Only runs hooks for the specified provisioning layer.',
							args: [
								{
									name: 'layer',
								},
							],
						},
						{
							name: ['--platform'],
							description: 'Forces hooks to run for the specified platform.',
							args: [
								{
									name: 'platform',
								},
							],
						},
						{
							name: ['--service'],
							description: 'Only runs hooks for the specified service.',
							args: [
								{
									name: 'service',
								},
							],
						},
					],
					args: {
						name: 'name',
						suggestions: [
							'prebuild',
							'postbuild',
							'predeploy',
							'postdeploy',
							'predown',
							'postdown',
							'prepackage',
							'postpackage',
							'preprovision',
							'postprovision',
							'prepublish',
							'postpublish',
							'prerestore',
							'postrestore',
							'preup',
							'postup',
						],
					},
				},
			],
		},
		{
			name: ['infra'],
			description: 'Manage your Infrastructure as Code (IaC).',
			subcommands: [
				{
					name: ['generate', 'gen', 'synth'],
					description: 'Write IaC for your project to disk, allowing you to manually manage it.',
					options: [
						{
							name: ['--force'],
							description: 'Overwrite any existing files without prompting',
							isDangerous: true,
						},
					],
				},
			],
		},
		{
			name: ['init'],
			description: 'Initialize a new application.',
			options: [
				{
					name: ['--branch', '-b'],
					description: 'The template branch to initialize from. Must be used with a template argument (--template or -t).',
					args: [
						{
							name: 'branch',
						},
					],
				},
				{
					name: ['--filter', '-f'],
					description: 'The tag(s) used to filter template results. Supports comma-separated values.',
					isRepeatable: true,
					args: [
						{
							name: 'filter',
							generators: azdGenerators.listTemplateTags,
						},
					],
				},
				{
					name: ['--from-code'],
					description: 'Initializes a new application from your existing code.',
				},
				{
					name: ['--location', '-l'],
					description: 'Azure location for the new environment',
					args: [
						{
							name: 'location',
						},
					],
				},
				{
					name: ['--minimal', '-m'],
					description: 'Initializes a minimal project.',
				},
				{
					name: ['--subscription', '-s'],
					description: 'ID of an Azure subscription to use for the new environment',
					args: [
						{
							name: 'subscription',
						},
					],
				},
				{
					name: ['--template', '-t'],
					description: 'Initializes a new application from a template. You can use a Full URI, <owner>/<repository>, <repository> if it\'s part of the azure-samples organization, or a local directory path (./dir, ../dir, or absolute path).',
					args: [
						{
							name: 'template',
							generators: azdGenerators.listTemplatesFiltered,
						},
					],
				},
				{
					name: ['--up'],
					description: 'Provision and deploy to Azure after initializing the project from a template.',
				},
			],
		},
		{
			name: ['mcp'],
			description: 'Manage Model Context Protocol (MCP) server. (Alpha)',
			subcommands: [
				{
					name: ['start'],
					description: 'Starts the MCP server.',
				},
			],
		},
		{
			name: ['monitor'],
			description: 'Monitor a deployed project.',
			options: [
				{
					name: ['--live'],
					description: 'Open a browser to Application Insights Live Metrics. Live Metrics is currently not supported for Python apps.',
				},
				{
					name: ['--logs'],
					description: 'Open a browser to Application Insights Logs.',
				},
				{
					name: ['--overview'],
					description: 'Open a browser to Application Insights Overview Dashboard.',
				},
			],
		},
		{
			name: ['package'],
			description: 'Packages the project\'s code to be deployed to Azure.',
			options: [
				{
					name: ['--all'],
					description: 'Packages all services that are listed in azure.yaml',
				},
				{
					name: ['--output-path'],
					description: 'File or folder path where the generated packages will be saved.',
					args: [
						{
							name: 'output-path',
						},
					],
				},
			],
			args: {
				name: 'service',
				isOptional: true,
			},
		},
		{
			name: ['pipeline'],
			description: 'Manage and configure your deployment pipelines.',
			subcommands: [
				{
					name: ['config'],
					description: 'Configure your deployment pipeline to connect securely to Azure. (Beta)',
					options: [
						{
							name: ['--applicationServiceManagementReference', '-m'],
							description: 'Service Management Reference. References application or service contact information from a Service or Asset Management database. This value must be a Universally Unique Identifier (UUID). You can set this value globally by running azd config set pipeline.config.applicationServiceManagementReference <UUID>.',
							args: [
								{
									name: 'applicationServiceManagementReference',
								},
							],
						},
						{
							name: ['--auth-type'],
							description: 'The authentication type used between the pipeline provider and Azure for deployment. Valid values: federated, client-credentials. Defaults to federated (OIDC) for new pipelines. Reruns reuse the saved method.',
							args: [
								{
									name: 'auth-type',
									suggestions: ['federated', 'client-credentials'],
								},
							],
						},
						{
							name: ['--principal-id'],
							description: 'The client id of the service principal to use to grant access to Azure resources as part of the pipeline.',
							args: [
								{
									name: 'principal-id',
								},
							],
						},
						{
							name: ['--principal-name'],
							description: 'The name of the service principal to use to grant access to Azure resources as part of the pipeline.',
							args: [
								{
									name: 'principal-name',
								},
							],
						},
						{
							name: ['--principal-role'],
							description: 'The roles to assign to the service principal. By default the service principal will be granted the Contributor and User Access Administrator roles.',
							isRepeatable: true,
							args: [
								{
									name: 'principal-role',
								},
							],
						},
						{
							name: ['--provider'],
							description: 'The pipeline provider to use (github for Github Actions and azdo for Azure Pipelines).',
							args: [
								{
									name: 'provider',
									suggestions: ['github', 'azdo'],
								},
							],
						},
						{
							name: ['--remote-name'],
							description: 'The name of the git remote to configure the pipeline to run on.',
							args: [
								{
									name: 'remote-name',
								},
							],
						},
					],
				},
			],
		},
		{
			name: ['provision'],
			description: 'Provision Azure resources for your project.',
			options: [
				{
					name: ['--location', '-l'],
					description: 'Azure location for the new environment',
					args: [
						{
							name: 'location',
						},
					],
				},
				{
					name: ['--no-state'],
					description: '(Bicep only) Forces a fresh deployment based on current Bicep template files, ignoring any stored deployment state.',
				},
				{
					name: ['--preview'],
					description: 'Preview changes to Azure resources.',
				},
				{
					name: ['--subscription'],
					description: 'ID of an Azure subscription to use for the new environment',
					args: [
						{
							name: 'subscription',
						},
					],
				},
			],
			args: {
				name: 'layer',
				isOptional: true,
			},
		},
		{
			name: ['publish'],
			description: 'Publish a service image or reuse an existing passthrough image.',
			options: [
				{
					name: ['--all'],
					description: 'Publishes all services that are listed in azure.yaml',
				},
				{
					name: ['--from-package'],
					description: 'Publishes the service from a container image (image tag).',
					args: [
						{
							name: 'image-tag',
						},
					],
				},
				{
					name: ['--to'],
					description: 'The target container image in the form \'[registry/]repository[:tag]\' to publish to.',
					args: [
						{
							name: 'image-tag',
						},
					],
				},
			],
			args: {
				name: 'service',
				isOptional: true,
			},
		},
		{
			name: ['restore'],
			description: 'Restores the project\'s dependencies.',
			options: [
				{
					name: ['--all'],
					description: 'Restores all services that are listed in azure.yaml',
				},
			],
			args: {
				name: 'service',
				isOptional: true,
			},
		},
		{
			name: ['show'],
			description: 'Display information about your project and its resources.',
			options: [
				{
					name: ['--show-secrets'],
					description: 'Unmask secrets in output.',
					isDangerous: true,
				},
			],
			args: {
				name: 'resource-name|resource-id',
				isOptional: true,
			},
		},
		{
			name: ['template'],
			description: 'Find and view template details.',
			subcommands: [
				{
					name: ['list', 'ls'],
					description: 'Show list of sample azd templates. (Beta)',
					options: [
						{
							name: ['--filter', '-f'],
							description: 'The tag(s) used to filter template results. Supports comma-separated values.',
							isRepeatable: true,
							args: [
								{
									name: 'filter',
									generators: azdGenerators.listTemplateTags,
								},
							],
						},
						{
							name: ['--source', '-s'],
							description: 'Filters templates by source.',
							args: [
								{
									name: 'source',
								},
							],
						},
					],
				},
				{
					name: ['show'],
					description: 'Show details for a given template. (Beta)',
					args: {
						name: 'template',
						generators: azdGenerators.listTemplates,
					},
				},
				{
					name: ['source'],
					description: 'View and manage template sources. (Beta)',
					subcommands: [
						{
							name: ['add'],
							description: 'Adds an azd template source with the specified key. (Beta)',
							options: [
								{
									name: ['--location', '-l'],
									description: 'Location of the template source. Required when using type flag.',
									args: [
										{
											name: 'location',
										},
									],
								},
								{
									name: ['--name', '-n'],
									description: 'Display name of the template source.',
									args: [
										{
											name: 'name',
										},
									],
								},
								{
									name: ['--type', '-t'],
									description: 'Kind of the template source. Supported types are \'file\', \'url\' and \'gh\'.',
									args: [
										{
											name: 'type',
										},
									],
								},
							],
							args: {
								name: 'key',
							},
						},
						{
							name: ['list', 'ls'],
							description: 'Lists the configured azd template sources. (Beta)',
						},
						{
							name: ['remove'],
							description: 'Removes the specified azd template source (Beta)',
							args: {
								name: 'key',
							},
						},
					],
				},
			],
		},
		{
			name: ['tool'],
			description: 'Manage Azure development tools.',
			subcommands: [
				{
					name: ['check'],
					description: 'Check for tool updates.',
				},
				{
					name: ['install'],
					description: 'Install specified tools.',
					options: [
						{
							name: ['--agent'],
							description: 'Install the skill for the specified agent(s): copilot, claude. Use --agent all for every detected agent (skill tools only)',
							isRepeatable: true,
							args: [
								{
									name: 'agent',
								},
							],
						},
						{
							name: ['--all'],
							description: 'Install all recommended tools',
						},
						{
							name: ['--dry-run'],
							description: 'Preview what would be installed without making changes',
						},
					],
					args: {
						name: 'tool-name',
						isOptional: true,
						isVariadic: true,
					},
				},
				{
					name: ['list'],
					description: 'List all tools with status.',
				},
				{
					name: ['show'],
					description: 'Show details for a specific tool.',
					args: {
						name: 'tool-name',
					},
				},
				{
					name: ['uninstall'],
					description: 'Uninstall installed tools.',
					options: [
						{
							name: ['--agent'],
							description: 'Uninstall the skill from the specified agent(s): copilot, claude. Use --agent all (or omit --agent) to remove the skill from every agent it is installed through (skill tools only)',
							isRepeatable: true,
							args: [
								{
									name: 'agent',
								},
							],
						},
						{
							name: ['--all'],
							description: 'Uninstall all installed tools',
						},
						{
							name: ['--dry-run'],
							description: 'Preview what would be uninstalled without making changes',
						},
					],
					args: {
						name: 'tool-name',
						isOptional: true,
						isVariadic: true,
					},
				},
				{
					name: ['update', 'upgrade'],
					description: 'Update installed tools.',
					options: [
						{
							name: ['--agent'],
							description: 'Update the skill for the specified agent(s): copilot, claude. Use --agent all for every detected agent (skill tools only)',
							isRepeatable: true,
							args: [
								{
									name: 'agent',
								},
							],
						},
						{
							name: ['--all'],
							description: 'Update all installed tools',
						},
						{
							name: ['--dry-run'],
							description: 'Preview what would be updated without making changes',
						},
					],
					args: {
						name: 'tool-name',
						isOptional: true,
						isVariadic: true,
					},
				},
			],
		},
		{
			name: ['up'],
			description: 'Provision and deploy your project to Azure with a single command.',
			options: [
				{
					name: ['--location', '-l'],
					description: 'Azure location for the new environment',
					args: [
						{
							name: 'location',
						},
					],
				},
				{
					name: ['--subscription'],
					description: 'ID of an Azure subscription to use for the new environment',
					args: [
						{
							name: 'subscription',
						},
					],
				},
			],
		},
		{
			name: ['update'],
			description: 'Updates azd to the latest version.',
			options: [
				{
					name: ['--channel'],
					description: 'Update channel: stable or daily.',
					args: [
						{
							name: 'channel',
						},
					],
				},
				{
					name: ['--check-interval-hours'],
					description: 'Override the update check interval in hours.',
					args: [
						{
							name: 'check-interval-hours',
						},
					],
				},
			],
		},
		{
			name: ['version'],
			description: 'Print the version number of Azure Developer CLI.',
		},
		{
			name: ['x'],
			description: 'This extension provides a set of tools for azd extension developers to test and debug their extensions.',
			subcommands: [
				{
					name: ['build'],
					description: 'Build the azd extension project',
					options: [
						{
							name: ['--all'],
							description: 'When set builds for all os/platforms. Defaults to the current os/platform only.',
						},
						{
							name: ['--output', '-o'],
							description: 'Path to the output directory.',
							args: [
								{
									name: 'output',
								},
							],
						},
						{
							name: ['--skip-install'],
							description: 'When set skips reinstalling extension after successful build.',
						},
					],
				},
				{
					name: ['init'],
					description: 'Initialize a new azd extension project',
					options: [
						{
							name: ['--capabilities'],
							description: 'The list of capabilities for the extension (e.g., custom-commands,lifecycle-events,mcp-server,service-target-provider,framework-service-provider,metadata,provisioning-provider,infra-generation-provider,add-provider,validation-provider).',
							isRepeatable: true,
							args: [
								{
									name: 'capabilities',
								},
							],
						},
						{
							name: ['--codeowners'],
							description: 'GitHub handles or teams for the generated CODEOWNERS entry when --internal is set.',
							isRepeatable: true,
							args: [
								{
									name: 'codeowners',
								},
							],
						},
						{
							name: ['--id'],
							description: 'The extension identifier (e.g., company.extension).',
							args: [
								{
									name: 'id',
								},
							],
						},
						{
							name: ['--internal'],
							description: 'Scaffold Azure/azure-dev first-party extension files. Currently supports Go extensions only.',
						},
						{
							name: ['--language'],
							description: 'The programming language for the extension (go (recommended), dotnet, javascript, python).',
							args: [
								{
									name: 'language',
								},
							],
						},
						{
							name: ['--name'],
							description: 'The display name for the extension.',
							args: [
								{
									name: 'name',
								},
							],
						},
						{
							name: ['--namespace'],
							description: 'The namespace for the extension commands.',
							args: [
								{
									name: 'namespace',
								},
							],
						},
						{
							name: ['--registry', '-r'],
							description: 'When set will create a local extension source registry.',
						},
						{
							name: ['--tags'],
							description: 'Optional tags for the extension, comma-separated or repeatable (max 10 tags, 64 characters each).',
							isRepeatable: true,
							args: [
								{
									name: 'tags',
								},
							],
						},
					],
				},
				{
					name: ['pack'],
					description: 'Build and pack extension artifacts',
					options: [
						{
							name: ['--bundle'],
							description: 'Produce a single self-contained bundle (.zip) containing a registry.json and the extension artifacts, installable via \'azd extension install <bundle.zip>\'.',
						},
						{
							name: ['--input', '-i'],
							description: 'Path to the input directory.',
							args: [
								{
									name: 'input',
								},
							],
						},
						{
							name: ['--output', '-o'],
							description: 'Path to the artifacts output directory. If omitted, uses the local registry artifacts path.',
							args: [
								{
									name: 'output',
								},
							],
						},
						{
							name: ['--rebuild'],
							description: 'Rebuild the extension before packaging.',
						},
					],
				},
				{
					name: ['publish'],
					description: 'Publish the extension to the extension source',
					options: [
						{
							name: ['--artifacts'],
							description: 'Path to artifacts to process (comma-separated glob patterns, e.g. ./artifacts/*.zip,./artifacts/*.tar.gz)',
							isRepeatable: true,
							args: [
								{
									name: 'artifacts',
								},
							],
						},
						{
							name: ['--registry', '-r'],
							description: 'Path to the extension source registry',
							args: [
								{
									name: 'registry',
								},
							],
						},
						{
							name: ['--repo'],
							description: 'GitHub repository to create the release in (e.g. owner/repo)',
							args: [
								{
									name: 'repo',
								},
							],
						},
						{
							name: ['--version', '-v'],
							description: 'Version of the release',
							args: [
								{
									name: 'version',
								},
							],
						},
					],
				},
				{
					name: ['release'],
					description: 'Create a new extension release from the packaged artifacts',
					options: [
						{
							name: ['--artifacts'],
							description: 'Path to artifacts to upload to the release (comma-separated glob patterns, e.g. ./artifacts/*.zip,./artifacts/*.tar.gz)',
							isRepeatable: true,
							args: [
								{
									name: 'artifacts',
								},
							],
						},
						{
							name: ['--confirm'],
							description: 'Skip confirmation prompt',
						},
						{
							name: ['--draft', '-d'],
							description: 'Create a draft release',
						},
						{
							name: ['--notes', '-n'],
							description: 'Release notes',
							args: [
								{
									name: 'notes',
								},
							],
						},
						{
							name: ['--notes-file', '-F'],
							description: 'Read release notes from file (use "-" to read from standard input)',
							args: [
								{
									name: 'notes-file',
								},
							],
						},
						{
							name: ['--prerelease'],
							description: 'Create a pre-release version',
						},
						{
							name: ['--repo', '-r'],
							description: 'GitHub repository to create the release in (e.g. owner/repo)',
							args: [
								{
									name: 'repo',
								},
							],
						},
						{
							name: ['--title', '-t'],
							description: 'Title of the release',
							args: [
								{
									name: 'title',
								},
							],
						},
						{
							name: ['--version', '-v'],
							description: 'Version of the release',
							args: [
								{
									name: 'version',
								},
							],
						},
					],
				},
				{
					name: ['version'],
					description: 'Prints the version of the application',
				},
				{
					name: ['watch'],
					description: 'Watches the azd extension project for file changes and rebuilds it.',
				},
			],
		},
		{
			name: ['help'],
			description: 'Help about any command',
		},
	],
	options: [
		{
			name: ['--cwd', '-C'],
			description: 'Sets the current working directory.',
			isPersistent: true,
			args: [
				{
					name: 'cwd',
				},
			],
		},
		{
			name: ['--debug'],
			description: 'Enables debugging and diagnostics logging.',
			isPersistent: true,
		},
		{
			name: ['--environment', '-e'],
			description: 'The name of the environment to use.',
			isPersistent: true,
			args: [
				{
					name: 'environment',
				},
			],
		},
		{
			name: ['--no-prompt'],
			description: 'Runs without prompts. Uses existing values; fails if any required value or decision cannot be resolved automatically. Automatically enabled when azd detects a CI/CD or AI-agent environment; set AZD_NON_INTERACTIVE=false to opt out of that automatic enablement.',
			isPersistent: true,
		},
		{
			name: ['--docs'],
			description: 'Opens the documentation for azd in your web browser.',
			isPersistent: true,
		},
		{
			name: ['--help', '-h'],
			description: 'Gets help for azd.',
			isPersistent: true,
		},
	],
};

export default completionSpec;

