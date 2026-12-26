<?php

declare(strict_types=1);

namespace Temporal\Tests\Nexus;

use Temporal\Client\WorkflowOptions;
use Temporal\Nexus\Attribute\ServiceHandler;
use Temporal\Nexus\Exception\ErrorType;
use Temporal\Nexus\Exception\HandlerException;
use Temporal\Nexus\Exception\OperationException;
use Temporal\Nexus\Exception\RetryBehavior;
use Temporal\Nexus\Handler\OperationStartResult;
use Temporal\Nexus\Nexus;
use Temporal\Nexus\NexusClient;

#[ServiceHandler(GreetingService::class)]
class GreetingServiceHandler
{
    public function greet(string $name): string
    {
        return "Hello, {$name}!";
    }

    public function greetAsync(NexusClient $client, string $name): OperationStartResult
    {
        return $client->startWorkflow(
            GreetingHandlerWorkflow::class,
            WorkflowOptions::new()->withWorkflowId(Nexus::getStartDetails()->requestId),
            $name,
        );
    }

    public function fail(string $name): string
    {
        throw OperationException::failed("Cannot greet {$name}");
    }

    public function badRequest(string $name): string
    {
        throw HandlerException::create(
            ErrorType::BadRequest,
            "Invalid name: {$name}",
            retryBehavior: RetryBehavior::NonRetryable,
        );
    }

    public function cancelOperation(string $name): string
    {
        throw OperationException::canceled("Refused {$name}");
    }

    public function echoHeader(string $name): string
    {
        return Nexus::getCurrentOperationContext()->headers->get('x-custom') ?? '';
    }

    public function waitForCancel(NexusClient $client, string $name): OperationStartResult
    {
        return $client->startWorkflow(
            WaitForCancelWorkflow::class,
            WorkflowOptions::new()->withWorkflowId(Nexus::getStartDetails()->requestId),
            $name,
        );
    }
}
